package register

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/clientcmd"

	"open-cluster-management.io/sdk-go/pkg/basecontroller/factory"
)

// ControllerResyncInterval is exposed so that integration tests can crank up the constroller sync speed.
var ControllerResyncInterval = 5 * time.Minute

// secretController run process in driver to get credential and keeps the defeined secret in secretOption update-to-date
type secretController struct {
	SecretOption
	driver               RegisterDriver
	controllerName       string
	statusUpdater        StatusUpdateFunc
	additionalSecretData map[string][]byte
	secretToSave         *corev1.Secret
	condToSave           *metav1.Condition

	managementCoreClient corev1client.CoreV1Interface
}

// NewSecretController return an instance of secretController
func NewSecretController(
	secretOption SecretOption,
	driver RegisterDriver,
	statusUpdater StatusUpdateFunc,
	managementCoreClient corev1client.CoreV1Interface,
	managementSecretInformer cache.SharedIndexInformer,
	controllerName string,
) factory.Controller {
	additionalSecretData := map[string][]byte{}
	if secretOption.BootStrapKubeConfigFile != "" {
		bootstrapKubeCfg, err := clientcmd.LoadFromFile(secretOption.BootStrapKubeConfigFile)
		if err != nil {
			utilruntime.Must(err)
		}
		kubeConfigTemplate, err := BaseKubeConfigFromBootStrap(bootstrapKubeCfg)
		if err != nil {
			utilruntime.Must(err)
		}
		kubeConfig := driver.BuildKubeConfigFromTemplate(kubeConfigTemplate)
		if kubeConfig != nil {
			kubeconfigData, err := clientcmd.Write(*kubeConfig)
			if err != nil {
				utilruntime.Must(err)
			}
			additionalSecretData[KubeconfigFile] = kubeconfigData
		}
	}

	if len(secretOption.ClusterName) > 0 {
		additionalSecretData[ClusterNameFile] = []byte(secretOption.ClusterName)
	}

	if len(secretOption.AgentName) > 0 {
		additionalSecretData[AgentNameFile] = []byte(secretOption.AgentName)
	}

	c := secretController{
		SecretOption:         secretOption,
		driver:               driver,
		controllerName:       controllerName,
		statusUpdater:        statusUpdater,
		additionalSecretData: additionalSecretData,
		managementCoreClient: managementCoreClient,
	}

	f := factory.New().
		WithFilteredEventsInformersQueueKeysFunc(func(obj runtime.Object) []string {
			return []string{factory.DefaultQueueKey}
		}, func(obj interface{}) bool {
			accessor, err := meta.Accessor(obj)
			if err != nil {
				return false
			}
			// only enqueue a specific secret
			if accessor.GetNamespace() == c.SecretNamespace && accessor.GetName() == c.SecretName {
				return true
			}
			return false
		}, managementSecretInformer)

	driverInformer, driverFilter := driver.InformerHandler()
	if driverInformer != nil && driverFilter != nil {
		f = f.WithFilteredEventsInformersQueueKeysFunc(func(obj runtime.Object) []string {
			return []string{factory.DefaultQueueKey}
		}, driverFilter, driverInformer)
	} else if driverInformer != nil {
		f = f.WithInformers(driverInformer)
	}

	return f.WithSync(c.sync).
		ResyncEvery(ControllerResyncInterval).
		ToController(controllerName)
}

func (c *secretController) sync(ctx context.Context, syncCtx factory.SyncContext, _ string) error {
	// get secret containing client certificate
	secret, err := c.managementCoreClient.Secrets(c.SecretNamespace).Get(ctx, c.SecretName, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		secret = &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: c.SecretNamespace,
				Name:      c.SecretName,
			},
		}
	case err != nil:
		return fmt.Errorf("unable to get secret %q: %w", c.SecretNamespace+"/"+c.SecretName, err)
	}

	if secret.Data == nil {
		secret.Data = map[string][]byte{}
	}

	if c.secretToSave != nil {
		// Refresh the cached secret from the version just read from the API server
		// while retaining the pending data produced by the driver.
		switch {
		case secret.ResourceVersion == "":
			// The secret was deleted while a save was pending. Rebuild a clean
			// object carrying only mutable metadata and pending data so Create
			// cannot fail validation due to stale UID/DeletionTimestamp/ManagedFields.
			recreated := secret.DeepCopy()
			recreated.Type = c.secretToSave.Type
			if len(c.secretToSave.Labels) > 0 {
				recreated.Labels = maps.Clone(c.secretToSave.Labels)
			}
			if len(c.secretToSave.Annotations) > 0 {
				recreated.Annotations = maps.Clone(c.secretToSave.Annotations)
			}
			if len(c.secretToSave.OwnerReferences) > 0 {
				recreated.OwnerReferences = append([]metav1.OwnerReference(nil), c.secretToSave.OwnerReferences...)
			}
			recreated.Data = make(map[string][]byte, len(c.secretToSave.Data))
			for key, value := range c.secretToSave.Data {
				recreated.Data[key] = bytes.Clone(value)
			}
			c.secretToSave = recreated
		case c.secretToSave.ResourceVersion != secret.ResourceVersion:
			merged := secret.DeepCopy()
			if merged.Data == nil {
				merged.Data = map[string][]byte{}
			}
			for key, value := range c.secretToSave.Data {
				merged.Data[key] = value
			}
			c.secretToSave = merged
		}
	}

	var condToUpdate *metav1.Condition
	if c.secretToSave == nil {
		secret, condToUpdate, err = c.driver.Process(ctx, c.controllerName, secret, c.additionalSecretData, syncCtx.Recorder())
		// Status condition update strategy:
		// 1. If process fails or returns no secret, update status immediately before returning
		// 2. If process succeeds, cache the secret and save it first, then update status
		// This ensures status update happens after secret save to prevent duplicate CSR creation.
		if condToUpdate != nil && (err != nil || secret == nil) {
			if err := c.statusUpdater(ctx, *condToUpdate); err != nil {
				return err
			}
		}
		if err != nil {
			return err
		}
		if secret == nil {
			return nil
		}

		if len(c.additionalSecretData) > 0 {
			// append additional data into client certificate secret
			for k, v := range c.additionalSecretData {
				secret.Data[k] = v
			}
		}
		c.secretToSave = secret
		// Cache the condition alongside the secret so it survives save retries
		// (for example a 409 conflict followed by a successful update).
		c.condToSave = condToUpdate
	}

	// save the changes into secret
	if err := saveSecret(c.managementCoreClient, c.SecretNamespace, c.secretToSave); err != nil {
		return err
	}

	syncCtx.Recorder().Eventf(ctx, "SecretSave", "Secret %s/%s for %s is updated",
		c.SecretNamespace, c.SecretName, c.controllerName)
	// clean the cached secret and condition only after the save succeeds.
	c.secretToSave = nil
	condToUpdate = c.condToSave
	c.condToSave = nil

	// Update condition after successful secret save
	if condToUpdate != nil {
		return c.statusUpdater(ctx, *condToUpdate)
	}

	return nil
}

func saveSecret(spokeCoreClient corev1client.CoreV1Interface, secretNamespace string, secret *corev1.Secret) error {
	var err error
	if secret.ResourceVersion == "" {
		_, err = spokeCoreClient.Secrets(secretNamespace).Create(context.Background(), secret, metav1.CreateOptions{})
		return err
	}
	_, err = spokeCoreClient.Secrets(secretNamespace).Update(context.Background(), secret, metav1.UpdateOptions{})
	return err
}
