package work

import (
	"context"
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/rand"

	addonv1alpha1 "open-cluster-management.io/api/addon/v1alpha1"
	workv1client "open-cluster-management.io/api/client/work/clientset/versioned/typed/work/v1"
	ocmfeature "open-cluster-management.io/api/feature"
	workapiv1 "open-cluster-management.io/api/work/v1"

	"open-cluster-management.io/ocm/pkg/features"
	"open-cluster-management.io/ocm/pkg/work/helper"
	"open-cluster-management.io/ocm/test/integration/util"
)

const expectedOwnerKey = addonv1alpha1.HostingAddonAnnotationKey

var _ = Describe("ManifestWork expectedOwner", func() {
	var cancel context.CancelFunc
	var clusterName, workName, owner string
	works := func() workv1client.ManifestWorkInterface { return hubWorkClient.WorkV1().ManifestWorks(clusterName) }

	ssaForce := func() *workapiv1.UpdateStrategy {
		return &workapiv1.UpdateStrategy{Type: workapiv1.UpdateStrategyTypeServerSideApply,
			ServerSideApply: &workapiv1.ServerSideApplyConfig{Force: true}}
	}
	expectedOwner := func(policy workapiv1.ExpectedOwnerAdoptionPolicy) *workapiv1.ExpectedOwner {
		return &workapiv1.ExpectedOwner{AnnotationKey: expectedOwnerKey, Value: owner, AdoptionPolicy: policy}
	}
	clusterRole := func(name, ownerValue string, verbs ...string) *rbacv1.ClusterRole {
		role := &rbacv1.ClusterRole{
			TypeMeta:   metav1.TypeMeta{APIVersion: rbacv1.SchemeGroupVersion.String(), Kind: "ClusterRole"},
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Rules:      []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"configmaps"}, Verbs: verbs}},
		}
		if ownerValue != "" {
			role.Annotations = map[string]string{expectedOwnerKey: ownerValue}
		}
		return role
	}
	roleConfig := func(name string) workapiv1.ManifestConfigOption {
		return workapiv1.ManifestConfigOption{
			ResourceIdentifier: workapiv1.ResourceIdentifier{Group: rbacv1.GroupName, Resource: "clusterroles", Name: name},
			UpdateStrategy:     ssaForce(),
			ExpectedOwner:      expectedOwner(workapiv1.ExpectedOwnerAdoptionPolicyNone),
		}
	}
	manifestApplied := func(g Gomega, name string) *metav1.Condition {
		current, err := works().Get(context.Background(), workName, metav1.GetOptions{})
		g.Expect(err).NotTo(HaveOccurred())
		for _, manifest := range current.Status.ResourceStatus.Manifests {
			if manifest.ResourceMeta.Name == name {
				condition := meta.FindStatusCondition(manifest.Conditions, workapiv1.ManifestApplied)
				g.Expect(condition).NotTo(BeNil())
				g.Expect(condition.ObservedGeneration).To(Equal(current.Generation))
				return condition
			}
		}
		g.Expect(fmt.Errorf("no manifest condition for %s", name)).NotTo(HaveOccurred())
		return nil
	}
	appliedResources := func(g Gomega, work *workapiv1.ManifestWork) []workapiv1.AppliedManifestResourceMeta {
		amw, err := spokeWorkClient.WorkV1().AppliedManifestWorks().Get(context.Background(),
			util.AppliedManifestWorkName(hubHash, work), metav1.GetOptions{})
		g.Expect(err).NotTo(HaveOccurred())
		return amw.Status.AppliedResources
	}
	deleteClusterRole := func(ctx context.Context, name string) {
		err := spokeKubeClient.RbacV1().ClusterRoles().Delete(ctx, name, metav1.DeleteOptions{})
		if !apierrors.IsNotFound(err) {
			Expect(err).NotTo(HaveOccurred())
		}
	}

	BeforeEach(func(ctx SpecContext) {
		clusterName = rand.String(5)
		workName = fmt.Sprintf("expected-owner-work-%s", rand.String(5))
		owner = clusterName + "/addon"

		_, err := spokeKubeClient.CoreV1().Namespaces().Create(ctx,
			&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: clusterName}}, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())

		Expect(features.SpokeMutableFeatureGate.Set(fmt.Sprintf("%s=true", ocmfeature.ManifestWorkExpectedOwner))).To(Succeed())
		var runCtx context.Context
		runCtx, cancel = context.WithCancel(context.Background())
		go startWorkAgent(runCtx, clusterName)
	})

	AfterEach(func(ctx SpecContext) {
		if cancel != nil {
			cancel()
		}
		Expect(features.SpokeMutableFeatureGate.Set(fmt.Sprintf("%s=false", ocmfeature.ManifestWorkExpectedOwner))).To(Succeed())
		Expect(spokeKubeClient.CoreV1().Namespaces().Delete(ctx, clusterName, metav1.DeleteOptions{})).To(Succeed())
	})

	It("creates an absent resource, leaves foreign ones unchanged and tracks only the owned one", func(ctx SpecContext) {
		absent, unannotated, foreign := workName+"-absent", workName+"-unannotated", workName+"-foreign"
		for _, name := range []string{absent, unannotated, foreign} {
			DeferCleanup(deleteClusterRole, name)
		}
		roles := spokeKubeClient.RbacV1().ClusterRoles()
		liveUnannotated, err := roles.Create(ctx, clusterRole(unannotated, "", "get"), metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		liveForeign, err := roles.Create(ctx, clusterRole(foreign, "other/addon", "get"), metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())

		work := util.NewManifestWork(clusterName, workName, []workapiv1.Manifest{
			util.ToManifest(clusterRole(absent, owner, "get", "list")),
			util.ToManifest(clusterRole(unannotated, owner, "get", "list")),
			util.ToManifest(clusterRole(foreign, owner, "get", "list")),
		})
		work.Spec.ManifestConfigs = []workapiv1.ManifestConfigOption{roleConfig(absent), roleConfig(unannotated), roleConfig(foreign)}
		work, err = works().Create(ctx, work, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())

		Eventually(func(g Gomega) {
			g.Expect(manifestApplied(g, absent).Status).To(Equal(metav1.ConditionTrue))
			for _, name := range []string{unannotated, foreign} {
				condition := manifestApplied(g, name)
				g.Expect(condition.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(condition.Reason).To(Equal(workapiv1.AppliedManifestHostingResourceConflict))
			}
		}, eventuallyTimeout, eventuallyInterval).Should(Succeed())

		created, err := roles.Get(ctx, absent, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(created.Annotations[expectedOwnerKey]).To(Equal(owner))
		Expect(created.Rules[0].Verbs).To(Equal([]string{"get", "list"}))
		for _, live := range []*rbacv1.ClusterRole{liveUnannotated, liveForeign} {
			current, err := roles.Get(ctx, live.Name, metav1.GetOptions{})
			Expect(err).NotTo(HaveOccurred())
			Expect(current.ResourceVersion).To(Equal(live.ResourceVersion), "%s must not be written", live.Name)
		}

		Eventually(func(g Gomega) {
			resources := appliedResources(g, work)
			g.Expect(resources).To(HaveLen(1))
			g.Expect(resources[0].Name).To(Equal(absent))
			g.Expect(resources[0].UID).To(Equal(string(created.UID)))
			g.Expect(resources[0].ExpectedOwner).To(Equal(expectedOwner(workapiv1.ExpectedOwnerAdoptionPolicyNone)))
		}, eventuallyTimeout, eventuallyInterval).Should(Succeed())
		amw, err := spokeWorkClient.WorkV1().AppliedManifestWorks().Get(ctx, util.AppliedManifestWorkName(hubHash, work), metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(helper.IsOwnedBy(*helper.NewAppliedManifestWorkOwner(amw), created.OwnerReferences)).To(BeTrue())
	})

	It("removes a field declared at creation on update while keeping another manager's field", func(ctx SpecContext) {
		cm := util.NewConfigmap(clusterName, "owned", map[string]string{"keep": "yes", "remove": "yes"}, nil)
		cm.Annotations = map[string]string{expectedOwnerKey: owner}
		work := util.NewManifestWork(clusterName, workName, []workapiv1.Manifest{util.ToManifest(cm)})
		work.Spec.ManifestConfigs = []workapiv1.ManifestConfigOption{{
			ResourceIdentifier: workapiv1.ResourceIdentifier{Resource: "configmaps", Namespace: clusterName, Name: cm.Name},
			UpdateStrategy:     ssaForce(),
			ExpectedOwner:      expectedOwner(workapiv1.ExpectedOwnerAdoptionPolicyNone),
		}}
		_, err := works().Create(ctx, work, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		util.AssertWorkCondition(clusterName, workName, hubWorkClient, workapiv1.WorkApplied, metav1.ConditionTrue,
			[]metav1.ConditionStatus{metav1.ConditionTrue}, eventuallyTimeout, eventuallyInterval)

		maps := spokeKubeClient.CoreV1().ConfigMaps(clusterName)
		_, err = maps.Patch(ctx, cm.Name, types.MergePatchType, []byte(`{"data":{"external":"yes"}}`),
			metav1.PatchOptions{FieldManager: "external"})
		Expect(err).NotTo(HaveOccurred())

		delete(cm.Data, "remove")
		Eventually(func() error {
			current, err := works().Get(ctx, workName, metav1.GetOptions{})
			if err != nil {
				return err
			}
			current.Spec.Workload.Manifests = []workapiv1.Manifest{util.ToManifest(cm)}
			_, err = works().Update(ctx, current, metav1.UpdateOptions{})
			return err
		}, eventuallyTimeout, eventuallyInterval).Should(Succeed())
		Eventually(func(g Gomega) {
			result, err := maps.Get(ctx, cm.Name, metav1.GetOptions{})
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(result.Data).To(Equal(map[string]string{"keep": "yes", "external": "yes"}))
		}, eventuallyTimeout, eventuallyInterval).Should(Succeed())
	})

	It("keeps the fields of another Work that created the resource with another field manager", func(ctx SpecContext) {
		maps := spokeKubeClient.CoreV1().ConfigMaps(clusterName)
		data := map[string]string{}
		for i, key := range []string{"first", "second"} {
			cm := util.NewConfigmap(clusterName, "shared", map[string]string{key: "yes"}, nil)
			cm.Annotations = map[string]string{expectedOwnerKey: owner}
			work := util.NewManifestWork(clusterName, fmt.Sprintf("%s-%d", workName, i), []workapiv1.Manifest{util.ToManifest(cm)})
			strategy := ssaForce()
			strategy.ServerSideApply.FieldManager = "work-agent-" + key
			work.Spec.ManifestConfigs = []workapiv1.ManifestConfigOption{{
				ResourceIdentifier: workapiv1.ResourceIdentifier{Resource: "configmaps", Namespace: clusterName, Name: cm.Name},
				UpdateStrategy:     strategy,
				ExpectedOwner:      expectedOwner(workapiv1.ExpectedOwnerAdoptionPolicyNone),
			}}
			_, err := works().Create(ctx, work, metav1.CreateOptions{})
			Expect(err).NotTo(HaveOccurred())
			util.AssertWorkCondition(clusterName, work.Name, hubWorkClient, workapiv1.WorkApplied, metav1.ConditionTrue,
				[]metav1.ConditionStatus{metav1.ConditionTrue}, eventuallyTimeout, eventuallyInterval)

			data[key] = "yes"
			shared, err := maps.Get(ctx, cm.Name, metav1.GetOptions{})
			Expect(err).NotTo(HaveOccurred())
			Expect(shared.Data).To(Equal(data))
		}
	})

	It("adopts an unannotated Namespace only with AdoptIfUnannotated", func(ctx SpecContext) {
		adoptName, keepName := workName+"-adopt", workName+"-keep"
		namespaces := spokeKubeClient.CoreV1().Namespaces()
		toAdopt, err := namespaces.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: adoptName}}, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		toKeep, err := namespaces.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: keepName}}, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func(ctx SpecContext) {
			for _, name := range []string{adoptName, keepName} {
				_ = namespaces.Delete(ctx, name, metav1.DeleteOptions{})
			}
		})

		namespaceManifest := func(name string, labels map[string]string) workapiv1.Manifest {
			return util.ToManifest(&corev1.Namespace{
				TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Namespace"},
				ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels,
					Annotations: map[string]string{expectedOwnerKey: owner}},
			})
		}
		namespaceConfig := func(name string, policy workapiv1.ExpectedOwnerAdoptionPolicy) workapiv1.ManifestConfigOption {
			return workapiv1.ManifestConfigOption{
				ResourceIdentifier: workapiv1.ResourceIdentifier{Resource: "namespaces", Name: name},
				UpdateStrategy:     ssaForce(),
				ExpectedOwner:      expectedOwner(policy),
			}
		}
		work := util.NewManifestWork(clusterName, workName, []workapiv1.Manifest{namespaceManifest(adoptName, nil), namespaceManifest(keepName, nil)})
		work.Spec.ManifestConfigs = []workapiv1.ManifestConfigOption{
			namespaceConfig(adoptName, workapiv1.ExpectedOwnerAdoptionPolicyAdoptIfUnannotated),
			namespaceConfig(keepName, workapiv1.ExpectedOwnerAdoptionPolicyNone),
		}
		work, err = works().Create(ctx, work, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())

		Eventually(func(g Gomega) {
			g.Expect(manifestApplied(g, adoptName).Status).To(Equal(metav1.ConditionTrue))
			g.Expect(manifestApplied(g, keepName).Reason).To(Equal(workapiv1.AppliedManifestHostingResourceConflict))
		}, eventuallyTimeout, eventuallyInterval).Should(Succeed())

		adopted, err := namespaces.Get(ctx, adoptName, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(adopted.UID).To(Equal(toAdopt.UID))
		Expect(adopted.Annotations[expectedOwnerKey]).To(Equal(owner))
		kept, err := namespaces.Get(ctx, keepName, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(kept.ResourceVersion).To(Equal(toKeep.ResourceVersion))

		By("not adopting the tracked Namespace again after its owner annotation is removed")
		Eventually(func(g Gomega) {
			resources := appliedResources(g, work)
			g.Expect(resources).To(HaveLen(1))
			g.Expect(resources[0].UID).To(Equal(string(toAdopt.UID)))
		}, eventuallyTimeout, eventuallyInterval).Should(Succeed())
		_, err = namespaces.Patch(ctx, adoptName, types.JSONPatchType,
			[]byte(`[{"op":"remove","path":"/metadata/annotations/addon.open-cluster-management.io~1hosting-addon"}]`),
			metav1.PatchOptions{})
		Expect(err).NotTo(HaveOccurred())
		Eventually(func() error {
			current, err := works().Get(ctx, workName, metav1.GetOptions{})
			if err != nil {
				return err
			}
			// A new generation makes the agent apply the Namespace again.
			current.Spec.Workload.Manifests[0] = namespaceManifest(adoptName, map[string]string{"revision": "2"})
			_, err = works().Update(ctx, current, metav1.UpdateOptions{})
			return err
		}, eventuallyTimeout, eventuallyInterval).Should(Succeed())
		Eventually(func(g Gomega) {
			g.Expect(manifestApplied(g, adoptName).Reason).To(Equal(workapiv1.AppliedManifestHostingResourceConflict))
		}, eventuallyTimeout, eventuallyInterval).Should(Succeed())
		current, err := namespaces.Get(ctx, adoptName, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(current.Annotations).NotTo(HaveKey(expectedOwnerKey))
	})

	It("keeps tracking an owned resource whose update the API server rejects", func(ctx SpecContext) {
		name := workName + "-binding"
		DeferCleanup(func(ctx SpecContext) {
			_ = spokeKubeClient.RbacV1().ClusterRoleBindings().Delete(ctx, name, metav1.DeleteOptions{})
		})
		binding := &rbacv1.ClusterRoleBinding{
			TypeMeta:   metav1.TypeMeta{APIVersion: rbacv1.SchemeGroupVersion.String(), Kind: "ClusterRoleBinding"},
			ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: map[string]string{expectedOwnerKey: owner}},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "original"},
		}
		work := util.NewManifestWork(clusterName, workName, []workapiv1.Manifest{util.ToManifest(binding)})
		work.Spec.ManifestConfigs = []workapiv1.ManifestConfigOption{{
			ResourceIdentifier: workapiv1.ResourceIdentifier{Group: rbacv1.GroupName, Resource: "clusterrolebindings", Name: name},
			UpdateStrategy:     ssaForce(),
			ExpectedOwner:      expectedOwner(workapiv1.ExpectedOwnerAdoptionPolicyNone),
		}}
		work, err := works().Create(ctx, work, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		util.AssertWorkCondition(clusterName, workName, hubWorkClient, workapiv1.WorkApplied, metav1.ConditionTrue,
			[]metav1.ConditionStatus{metav1.ConditionTrue}, eventuallyTimeout, eventuallyInterval)
		live, err := spokeKubeClient.RbacV1().ClusterRoleBindings().Get(ctx, name, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())

		binding.RoleRef.Name = "different"
		Eventually(func() error {
			current, err := works().Get(ctx, workName, metav1.GetOptions{})
			if err != nil {
				return err
			}
			current.Spec.Workload.Manifests = []workapiv1.Manifest{util.ToManifest(binding)}
			_, err = works().Update(ctx, current, metav1.UpdateOptions{})
			return err
		}, eventuallyTimeout, eventuallyInterval).Should(Succeed())

		Eventually(func(g Gomega) {
			condition := manifestApplied(g, name)
			g.Expect(condition.Reason).To(Equal(workapiv1.AppliedManifestFailed))
			g.Expect(condition.Message).To(ContainSubstring("roleRef"))
			resources := appliedResources(g, work)
			g.Expect(resources).To(HaveLen(1))
			g.Expect(resources[0].UID).To(Equal(string(live.UID)))
		}, eventuallyTimeout, eventuallyInterval).Should(Succeed())
	})
	// dataConfig reads the "phase" value of a ConfigMap, and completes the manifest when the phase is "done".
	dataConfig := func(name string, expected *workapiv1.ExpectedOwner) workapiv1.ManifestConfigOption {
		return workapiv1.ManifestConfigOption{
			ResourceIdentifier: workapiv1.ResourceIdentifier{Resource: "configmaps", Namespace: clusterName, Name: name},
			UpdateStrategy:     ssaForce(),
			ExpectedOwner:      expected,
			FeedbackRules: []workapiv1.FeedbackRule{{Type: workapiv1.JSONPathsType,
				JsonPaths: []workapiv1.JsonPath{{Name: "phase", Path: ".data.phase"}}}},
			ConditionRules: []workapiv1.ConditionRule{{Type: workapiv1.CelConditionExpressionsType,
				Condition: workapiv1.ManifestComplete, CelExpressions: []string{`object.data.phase == "done"`}}},
		}
	}
	dataConfigMap := func(name, ownerValue, phase string) *corev1.ConfigMap {
		cm := util.NewConfigmap(clusterName, name, map[string]string{"phase": phase}, nil)
		cm.Annotations = map[string]string{expectedOwnerKey: ownerValue}
		return cm
	}

	It("reports no status from an object of another owner, and recovers when the owner is restored", func(ctx SpecContext) {
		maps := spokeKubeClient.CoreV1().ConfigMaps(clusterName)
		live, err := maps.Create(ctx, dataConfigMap("checked", "other/addon", "done"), metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())

		work := util.NewManifestWork(clusterName, workName, []workapiv1.Manifest{
			util.ToManifest(dataConfigMap("checked", owner, "done")), util.ToManifest(dataConfigMap("incomplete", owner, "running"))})
		work.Spec.ManifestConfigs = []workapiv1.ManifestConfigOption{
			dataConfig("checked", expectedOwner(workapiv1.ExpectedOwnerAdoptionPolicyNone)), dataConfig("incomplete", nil)}
		_, err = works().Create(ctx, work, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())

		assertConflict := func(g Gomega) {
			g.Expect(manifestApplied(g, "checked").Reason).To(Equal(workapiv1.AppliedManifestHostingResourceConflict))
			current, err := works().Get(context.Background(), workName, metav1.GetOptions{})
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(meta.IsStatusConditionFalse(current.Status.Conditions, workapiv1.WorkApplied)).To(BeTrue())
			g.Expect(meta.IsStatusConditionTrue(current.Status.Conditions, workapiv1.WorkComplete)).To(BeFalse())
			checked, sibling := current.Status.ResourceStatus.Manifests[0], current.Status.ResourceStatus.Manifests[1]
			g.Expect(checked.StatusFeedbacks.Values).To(BeEmpty())
			g.Expect(meta.FindStatusCondition(checked.Conditions, workapiv1.ManifestComplete)).To(BeNil())
			// The status controller is done with this Work once the sibling has its values.
			g.Expect(sibling.StatusFeedbacks.Values).To(HaveLen(1))
		}
		Eventually(assertConflict, eventuallyTimeout, eventuallyInterval).Should(Succeed())
		// Longer than the interval of the status controller, and of a retry after the conflict.
		Consistently(assertConflict, 10, eventuallyInterval).Should(Succeed())

		By("restoring the owner")
		live.Annotations[expectedOwnerKey] = owner
		_, err = maps.Update(ctx, live, metav1.UpdateOptions{})
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega) {
			g.Expect(manifestApplied(g, "checked").Status).To(Equal(metav1.ConditionTrue))
			current, err := works().Get(context.Background(), workName, metav1.GetOptions{})
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(meta.IsStatusConditionTrue(current.Status.Conditions, workapiv1.WorkApplied)).To(BeTrue())
			checked := current.Status.ResourceStatus.Manifests[0]
			g.Expect(checked.StatusFeedbacks.Values).To(HaveLen(1))
			g.Expect(meta.IsStatusConditionTrue(checked.Conditions, workapiv1.ManifestComplete)).To(BeTrue())
		}, eventuallyTimeout, eventuallyInterval).Should(Succeed())
	})

	It("reports a completed Work whose resource changed its owner, and recovers after that resource is deleted", func(ctx SpecContext) {
		maps := spokeKubeClient.CoreV1().ConfigMaps(clusterName)
		work := util.NewManifestWork(clusterName, workName, []workapiv1.Manifest{
			util.ToManifest(dataConfigMap("checked", owner, "done")), util.ToManifest(dataConfigMap("sibling", owner, "done"))})
		work.Spec.ManifestConfigs = []workapiv1.ManifestConfigOption{
			dataConfig("checked", expectedOwner(workapiv1.ExpectedOwnerAdoptionPolicyNone)), dataConfig("sibling", nil)}
		_, err := works().Create(ctx, work, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		assertWork := func(g Gomega, healthy bool) {
			current, err := works().Get(context.Background(), workName, metav1.GetOptions{})
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(meta.IsStatusConditionTrue(current.Status.Conditions, workapiv1.WorkApplied)).To(Equal(healthy))
			g.Expect(meta.IsStatusConditionTrue(current.Status.Conditions, workapiv1.WorkComplete)).To(Equal(healthy))
		}
		Eventually(assertWork, eventuallyTimeout, eventuallyInterval).WithArguments(true).Should(Succeed())

		_, err = maps.Patch(ctx, "checked", types.MergePatchType,
			[]byte(fmt.Sprintf(`{"metadata":{"annotations":{%q:"other/addon"}}}`, expectedOwnerKey)), metav1.PatchOptions{})
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega) {
			assertWork(g, false)
			g.Expect(manifestApplied(g, "checked").Reason).To(Equal(workapiv1.AppliedManifestHostingResourceConflict))
		}, eventuallyTimeout, eventuallyInterval).Should(Succeed())

		// The Work is applied again, although its sibling is still complete.
		Expect(maps.Delete(ctx, "checked", metav1.DeleteOptions{})).To(Succeed())
		Eventually(func(g Gomega) {
			assertWork(g, true)
			created, err := maps.Get(context.Background(), "checked", metav1.GetOptions{})
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(created.Annotations[expectedOwnerKey]).To(Equal(owner))
		}, eventuallyTimeout, eventuallyInterval).Should(Succeed())
	})

	It("applies and deletes nothing for a Work with an invalid expectedOwner", func(ctx SpecContext) {
		maps := spokeKubeClient.CoreV1().ConfigMaps(clusterName)
		work := util.NewManifestWork(clusterName, workName, []workapiv1.Manifest{util.ToManifest(dataConfigMap("previous", owner, "done"))})
		work, err := works().Create(ctx, work, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		var tracked []workapiv1.AppliedManifestResourceMeta
		Eventually(func(g Gomega) {
			g.Expect(manifestApplied(g, "previous").Status).To(Equal(metav1.ConditionTrue))
			tracked = appliedResources(g, work)
			g.Expect(tracked).To(HaveLen(1))
		}, eventuallyTimeout, eventuallyInterval).Should(Succeed())

		// The CRD accepts a partial wildcard, and this suite has no webhook.
		Eventually(func() error {
			current, err := works().Get(ctx, workName, metav1.GetOptions{})
			if err != nil {
				return err
			}
			current.Spec.Workload.Manifests = []workapiv1.Manifest{
				util.ToManifest(dataConfigMap("next", owner, "done")), util.ToManifest(dataConfigMap("sibling", owner, "done"))}
			current.Spec.ManifestConfigs = []workapiv1.ManifestConfigOption{
				dataConfig("next-*", expectedOwner(workapiv1.ExpectedOwnerAdoptionPolicyNone))}
			_, err = works().Update(ctx, current, metav1.UpdateOptions{})
			return err
		}, eventuallyTimeout, eventuallyInterval).Should(Succeed())
		Eventually(func(g Gomega) {
			for _, name := range []string{"next", "sibling"} {
				g.Expect(manifestApplied(g, name).Status).To(Equal(metav1.ConditionFalse))
			}
		}, eventuallyTimeout, eventuallyInterval).Should(Succeed())
		Consistently(func(g Gomega) {
			previous, err := maps.Get(ctx, "previous", metav1.GetOptions{})
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(previous.DeletionTimestamp).To(BeNil())
			for _, name := range []string{"next", "sibling"} {
				_, err := maps.Get(ctx, name, metav1.GetOptions{})
				g.Expect(apierrors.IsNotFound(err)).To(BeTrue())
			}
			g.Expect(appliedResources(g, work)).To(Equal(tracked))
		}, 5, eventuallyInterval).Should(Succeed())
	})
})
