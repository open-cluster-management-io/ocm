package work

import (
	"context"
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/rand"

	workapiv1 "open-cluster-management.io/api/work/v1"

	"open-cluster-management.io/ocm/pkg/work/helper"
	"open-cluster-management.io/ocm/test/integration/util"
)

var _ = Describe("ManifestWork Update Strategy", func() {
	var cancel context.CancelFunc

	var workName string
	var clusterName string
	var work *workapiv1.ManifestWork
	var manifests []workapiv1.Manifest

	var err error

	BeforeEach(func(ctx SpecContext) {
		clusterName = rand.String(5)
		workName = fmt.Sprintf("update-strategy-work-%s", rand.String(5))

		ns := &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{Name: clusterName},
		}
		_, err := spokeKubeClient.CoreV1().Namespaces().Create(ctx, ns, metav1.CreateOptions{})
		Expect(err).ToNot(HaveOccurred())

		var runCtx context.Context
		runCtx, cancel = context.WithCancel(context.Background())
		go startWorkAgent(runCtx, clusterName)

		// reset manifests
		manifests = nil
	})

	JustBeforeEach(func() {
		work = util.NewManifestWork(clusterName, workName, manifests)
	})

	AfterEach(func(ctx SpecContext) {
		if cancel != nil {
			cancel()
		}
		err := spokeKubeClient.CoreV1().Namespaces().Delete(ctx, clusterName, metav1.DeleteOptions{})
		Expect(err).ToNot(HaveOccurred())
	})

	It("removes a field declared at hosting claim creation while preserving other managers' fields", func(ctx SpecContext) {
		cm := util.NewConfigmap(clusterName, "claim", map[string]string{"keep": "yes", "remove": "yes"}, nil)
		cm.Annotations = map[string]string{helper.HostingAddonAnnotation: clusterName + "/addon"}
		work.Labels = map[string]string{helper.HostingOwnerLabel: clusterName + "_addon"}
		work.Spec.Workload.Manifests = []workapiv1.Manifest{util.ToManifest(cm)}
		work.Spec.ManifestConfigs = []workapiv1.ManifestConfigOption{{
			ResourceIdentifier: workapiv1.ResourceIdentifier{Resource: "configmaps", Namespace: clusterName, Name: cm.Name},
			UpdateStrategy: &workapiv1.UpdateStrategy{Type: workapiv1.UpdateStrategyTypeServerSideApply,
				ServerSideApply: &workapiv1.ServerSideApplyConfig{Force: true}},
		}}
		works := hubWorkClient.WorkV1().ManifestWorks(clusterName)
		_, err := works.Create(ctx, work, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		util.AssertWorkCondition(clusterName, workName, hubWorkClient, workapiv1.WorkApplied, metav1.ConditionTrue,
			[]metav1.ConditionStatus{metav1.ConditionTrue}, eventuallyTimeout, eventuallyInterval)
		maps := spokeKubeClient.CoreV1().ConfigMaps(clusterName)
		_, err = maps.Patch(ctx, cm.Name, types.MergePatchType, []byte(`{"data":{"external":"yes"}}`), metav1.PatchOptions{FieldManager: "external"})
		Expect(err).NotTo(HaveOccurred())
		delete(cm.Data, "remove")
		Eventually(func() error {
			current, err := works.Get(ctx, workName, metav1.GetOptions{})
			if err != nil {
				return err
			}
			current.Spec.Workload.Manifests = []workapiv1.Manifest{util.ToManifest(cm)}
			_, err = works.Update(ctx, current, metav1.UpdateOptions{})
			return err
		}, eventuallyTimeout, eventuallyInterval).Should(Succeed())
		Eventually(func(g Gomega) {
			result, err := maps.Get(ctx, cm.Name, metav1.GetOptions{})
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(result.Data).To(Equal(map[string]string{"keep": "yes", "external": "yes"}))
		}, eventuallyTimeout, eventuallyInterval).Should(Succeed())

		By("using the same SSA manager in a second Work without transferring the first Work's owner reference")
		second := work.DeepCopy()
		second.Name += "-second"
		second.Spec.Workload.Manifests = []workapiv1.Manifest{util.ToManifest(cm)}
		_, err = works.Create(ctx, second, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		util.AssertWorkCondition(clusterName, second.Name, hubWorkClient, workapiv1.WorkApplied, metav1.ConditionTrue,
			[]metav1.ConditionStatus{metav1.ConditionTrue}, eventuallyTimeout, eventuallyInterval)
		shared, err := maps.Get(ctx, cm.Name, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(shared.OwnerReferences).To(HaveLen(2))
		Expect(works.Delete(ctx, second.Name, metav1.DeleteOptions{})).To(Succeed())
		Eventually(func() bool {
			_, err := works.Get(ctx, second.Name, metav1.GetOptions{})
			return apierrors.IsNotFound(err)
		}, eventuallyTimeout, eventuallyInterval).Should(BeTrue())
		survivor, err := maps.Get(ctx, cm.Name, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(survivor.UID).To(Equal(shared.UID))
		Expect(survivor.OwnerReferences).To(HaveLen(1))
		Expect(survivor.OwnerReferences[0].Name).To(Equal(util.AppliedManifestWorkName(hubHash, work)))

		By("honoring selective orphaning when a formerly writable claim is retired read-only")
		Eventually(func() error {
			current, err := works.Get(ctx, workName, metav1.GetOptions{})
			if err != nil {
				return err
			}
			current.Spec.ManifestConfigs[0].UpdateStrategy = &workapiv1.UpdateStrategy{Type: workapiv1.UpdateStrategyTypeReadOnly}
			current.Spec.DeleteOption = &workapiv1.DeleteOption{
				PropagationPolicy: workapiv1.DeletePropagationPolicyTypeSelectivelyOrphan,
				SelectivelyOrphan: &workapiv1.SelectivelyOrphan{OrphaningRules: []workapiv1.OrphaningRule{{
					Resource: "configmaps", Namespace: clusterName, Name: cm.Name,
				}}},
			}
			_, err = works.Update(ctx, current, metav1.UpdateOptions{})
			return err
		}, eventuallyTimeout, eventuallyInterval).Should(Succeed())
		Expect(works.Delete(ctx, workName, metav1.DeleteOptions{})).To(Succeed())
		Eventually(func() bool {
			_, err := works.Get(ctx, workName, metav1.GetOptions{})
			return apierrors.IsNotFound(err)
		}, eventuallyTimeout, eventuallyInterval).Should(BeTrue())
		orphan, err := maps.Get(ctx, cm.Name, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(orphan.UID).To(Equal(shared.UID))
		Expect(orphan.OwnerReferences).To(BeEmpty())

	})

	It("cleans up an acquired hosting claim after an invalid update and preserves a foreign binding", func(ctx SpecContext) {
		works := hubWorkClient.WorkV1().ManifestWorks(clusterName)
		bindings := spokeKubeClient.RbacV1().ClusterRoleBindings()
		owner := clusterName + "/addon"
		owned := &rbacv1.ClusterRoleBinding{
			TypeMeta:   metav1.TypeMeta{APIVersion: rbacv1.SchemeGroupVersion.String(), Kind: "ClusterRoleBinding"},
			ObjectMeta: metav1.ObjectMeta{Name: workName, Annotations: map[string]string{helper.HostingAddonAnnotation: owner}},
			RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "original"},
		}
		live, err := bindings.Create(ctx, owned, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		foreign := owned.DeepCopy()
		foreign.Name += "-foreign"
		foreign.Annotations[helper.HostingAddonAnnotation] = "other/addon"
		other, err := bindings.Create(ctx, foreign, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func(ctx SpecContext) {
			Expect(bindings.Delete(ctx, foreign.Name, metav1.DeleteOptions{})).To(Succeed())
		})

		id := workapiv1.ResourceIdentifier{Group: rbacv1.GroupName, Resource: "clusterrolebindings", Name: owned.Name}
		work.Spec.Workload.Manifests = []workapiv1.Manifest{util.ToManifest(owned)}
		work.Spec.ManifestConfigs = []workapiv1.ManifestConfigOption{
			{ResourceIdentifier: id, UpdateStrategy: &workapiv1.UpdateStrategy{Type: workapiv1.UpdateStrategyTypeReadOnly}},
		}
		_, err = works.Create(ctx, work, metav1.CreateOptions{})
		Expect(err).NotTo(HaveOccurred())
		util.AssertWorkCondition(clusterName, workName, hubWorkClient, workapiv1.WorkApplied, metav1.ConditionTrue,
			[]metav1.ConditionStatus{metav1.ConditionTrue}, eventuallyTimeout, eventuallyInterval)

		By("adding the owner to the existing Work and requesting an immutable roleRef change")
		owned.RoleRef.Name = "different"
		foreign.Annotations[helper.HostingAddonAnnotation] = owner
		strategy := &workapiv1.UpdateStrategy{Type: workapiv1.UpdateStrategyTypeServerSideApply, ServerSideApply: &workapiv1.ServerSideApplyConfig{Force: true}}
		foreignID := id
		foreignID.Name = foreign.Name
		Eventually(func() error {
			current, err := works.Get(ctx, workName, metav1.GetOptions{})
			if err != nil {
				return err
			}
			current.Labels = map[string]string{helper.HostingOwnerLabel: clusterName + "_addon"}
			current.Spec.Workload.Manifests = []workapiv1.Manifest{util.ToManifest(owned), util.ToManifest(foreign)}
			current.Spec.ManifestConfigs = []workapiv1.ManifestConfigOption{
				{ResourceIdentifier: id, UpdateStrategy: strategy},
				{ResourceIdentifier: foreignID, UpdateStrategy: strategy,
					FeedbackRules: []workapiv1.FeedbackRule{{Type: workapiv1.JSONPathsType,
						JsonPaths: []workapiv1.JsonPath{{Name: "role", Path: ".roleRef.name"}}}},
					ConditionRules: []workapiv1.ConditionRule{{Type: workapiv1.CelConditionExpressionsType,
						Condition: workapiv1.ManifestComplete, CelExpressions: []string{"true"}}},
				},
			}
			_, err = works.Update(ctx, current, metav1.UpdateOptions{})
			return err
		}, eventuallyTimeout, eventuallyInterval).Should(Succeed())

		Eventually(func(g Gomega) {
			current, err := works.Get(ctx, workName, metav1.GetOptions{})
			g.Expect(err).NotTo(HaveOccurred())
			conditions := current.Status.ResourceStatus.Manifests
			g.Expect(conditions).To(HaveLen(2))
			for _, manifest := range conditions {
				condition := meta.FindStatusCondition(manifest.Conditions, workapiv1.ManifestApplied)
				g.Expect(condition).NotTo(BeNil())
				g.Expect(condition.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(condition.ObservedGeneration).To(Equal(current.Generation))
				if manifest.ResourceMeta.Name == foreign.Name {
					g.Expect(condition.Reason).To(Equal(helper.HostingResourceConflict))
					available := meta.FindStatusCondition(manifest.Conditions, workapiv1.ManifestAvailable)
					g.Expect(available).NotTo(BeNil())
					g.Expect(available.Status).To(Equal(metav1.ConditionUnknown))
					g.Expect(meta.IsStatusConditionTrue(manifest.Conditions, workapiv1.ManifestComplete)).To(BeFalse())
					g.Expect(manifest.StatusFeedbacks.Values).To(BeEmpty())
				} else {
					g.Expect(condition.Reason).To(Equal(workapiv1.AppliedManifestFailed))
					g.Expect(condition.Message).To(ContainSubstring("roleRef"))
				}
			}
			amw, err := spokeWorkClient.WorkV1().AppliedManifestWorks().Get(ctx, util.AppliedManifestWorkName(hubHash, work), metav1.GetOptions{})
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(helper.ExpectedHostingOwner(amw.Labels)).To(Equal(owner))
			g.Expect(amw.Status.AppliedResources).To(HaveLen(1))
			g.Expect(amw.Status.AppliedResources[0].UID).To(Equal(string(live.UID)))
			binding, err := bindings.Get(ctx, owned.Name, metav1.GetOptions{})
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(helper.IsOwnedBy(*helper.NewAppliedManifestWorkOwner(amw), binding.OwnerReferences)).To(BeTrue())
		}, eventuallyTimeout, eventuallyInterval).Should(Succeed())
		Expect(works.Delete(ctx, workName, metav1.DeleteOptions{})).To(Succeed())
		Eventually(func() bool {
			_, err := works.Get(ctx, workName, metav1.GetOptions{})
			return apierrors.IsNotFound(err)
		}, eventuallyTimeout, eventuallyInterval).Should(BeTrue())
		_, err = bindings.Get(ctx, owned.Name, metav1.GetOptions{})
		Expect(apierrors.IsNotFound(err)).To(BeTrue())
		survivor, err := bindings.Get(ctx, foreign.Name, metav1.GetOptions{})
		Expect(err).NotTo(HaveOccurred())
		Expect(survivor.UID).To(Equal(other.UID))
		Expect(survivor.OwnerReferences).To(BeEmpty())
	})

	Context("Create only strategy", func() {
		var object *unstructured.Unstructured

		BeforeEach(func() {
			object, _, err = util.NewDeployment(clusterName, "deploy1", "sa")
			Expect(err).ToNot(HaveOccurred())
			manifests = append(manifests, util.ToManifest(object))
		})

		It("deployed resource should not be updated when work is updated", func(ctx SpecContext) {
			work.Spec.ManifestConfigs = []workapiv1.ManifestConfigOption{
				{
					ResourceIdentifier: workapiv1.ResourceIdentifier{
						Group:     "apps",
						Resource:  "deployments",
						Namespace: clusterName,
						Name:      "deploy1",
					},
					UpdateStrategy: &workapiv1.UpdateStrategy{
						Type: workapiv1.UpdateStrategyTypeCreateOnly,
					},
				},
			}

			work, err = hubWorkClient.WorkV1().ManifestWorks(clusterName).Create(ctx, work, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())

			util.AssertWorkCondition(work.Namespace, work.Name, hubWorkClient, workapiv1.WorkApplied, metav1.ConditionTrue,
				[]metav1.ConditionStatus{metav1.ConditionTrue}, eventuallyTimeout, eventuallyInterval)

			// update work
			err = unstructured.SetNestedField(object.Object, int64(3), "spec", "replicas")
			Expect(err).ToNot(HaveOccurred())
			Eventually(func() error {
				updatedWork, err := hubWorkClient.WorkV1().ManifestWorks(clusterName).Get(ctx, work.Name, metav1.GetOptions{})
				if err != nil {
					return err
				}

				newWork := updatedWork.DeepCopy()
				newWork.Spec.Workload.Manifests[0] = util.ToManifest(object)

				pathBytes, err := util.NewWorkPatch(updatedWork, newWork)
				if err != nil {
					return err
				}

				_, err = hubWorkClient.WorkV1().ManifestWorks(clusterName).Patch(
					ctx, updatedWork.Name, types.MergePatchType, pathBytes, metav1.PatchOptions{})
				return err
			}, eventuallyTimeout, eventuallyInterval).ShouldNot(HaveOccurred())

			util.AssertWorkCondition(work.Namespace, work.Name, hubWorkClient, workapiv1.WorkApplied, metav1.ConditionTrue,
				[]metav1.ConditionStatus{metav1.ConditionTrue}, eventuallyTimeout, eventuallyInterval)

			Eventually(func() error {
				deploy, err := spokeKubeClient.AppsV1().Deployments(clusterName).Get(ctx, "deploy1", metav1.GetOptions{})
				if err != nil {
					return err
				}

				if *deploy.Spec.Replicas != 1 {
					return fmt.Errorf("replicas should not be changed")
				}

				return nil
			}, eventuallyTimeout, eventuallyInterval).ShouldNot(HaveOccurred())
		})
	})

	Context("Read only strategy", func() {
		var cm *corev1.ConfigMap
		BeforeEach(func(ctx SpecContext) {
			cm = util.NewConfigmap(clusterName, "cm1", map[string]string{"test": "testdata"}, []string{})
			_, err := spokeKubeClient.CoreV1().ConfigMaps(clusterName).Create(ctx, cm, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())
			manifests = append(manifests, util.ToManifest(cm))
		})

		AfterEach(func(ctx SpecContext) {
			err := spokeKubeClient.CoreV1().ConfigMaps(clusterName).Delete(ctx, "cm1", metav1.DeleteOptions{})
			Expect(err).ToNot(HaveOccurred())
		})

		It("read cm from the cluster", func(ctx SpecContext) {
			work.Spec.ManifestConfigs = []workapiv1.ManifestConfigOption{
				{
					ResourceIdentifier: workapiv1.ResourceIdentifier{
						Resource:  "configmaps",
						Namespace: clusterName,
						Name:      "cm1",
					},
					UpdateStrategy: &workapiv1.UpdateStrategy{
						Type: workapiv1.UpdateStrategyTypeReadOnly,
					},
					FeedbackRules: []workapiv1.FeedbackRule{
						{
							Type: workapiv1.JSONPathsType,
							JsonPaths: []workapiv1.JsonPath{
								{
									Name: "test",
									Path: ".data.test",
								},
							},
						},
					},
				},
			}

			work, err = hubWorkClient.WorkV1().ManifestWorks(clusterName).Create(ctx, work, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())

			util.AssertWorkCondition(work.Namespace, work.Name, hubWorkClient, workapiv1.WorkApplied, metav1.ConditionTrue,
				[]metav1.ConditionStatus{metav1.ConditionTrue}, eventuallyTimeout, eventuallyInterval)

			By("get configmap values from the work")
			Eventually(func() error {
				work, err = hubWorkClient.WorkV1().ManifestWorks(clusterName).Get(ctx, work.Name, metav1.GetOptions{})
				if err != nil {
					return err
				}

				if len(work.Status.ResourceStatus.Manifests) != 1 {
					return fmt.Errorf("the size of resource status is not correct, expect to be 1 but got %d", len(work.Status.ResourceStatus.Manifests))
				}

				values := work.Status.ResourceStatus.Manifests[0].StatusFeedbacks.Values

				expectedValues := []workapiv1.FeedbackValue{
					{
						Name: "test",
						Value: workapiv1.FieldValue{
							Type:   workapiv1.String,
							String: new("testdata"),
						},
					},
				}
				if !apiequality.Semantic.DeepEqual(values, expectedValues) {
					return fmt.Errorf("status feedback values are not correct, we got %v", values)
				}

				return nil
			}, eventuallyTimeout, eventuallyInterval).ShouldNot(HaveOccurred())

			By("update configmap")
			Eventually(func() error {
				cm, err := spokeKubeClient.CoreV1().ConfigMaps(clusterName).Get(ctx, "cm1", metav1.GetOptions{})
				if err != nil {
					return err
				}

				cm.Data["test"] = "testdata-updated"

				_, err = spokeKubeClient.CoreV1().ConfigMaps(clusterName).Update(ctx, cm, metav1.UpdateOptions{})
				return err
			}, eventuallyTimeout, eventuallyInterval).ShouldNot(HaveOccurred())

			By("get updated configmap values from the work")
			Eventually(func() error {
				work, err = hubWorkClient.WorkV1().ManifestWorks(clusterName).Get(ctx, work.Name, metav1.GetOptions{})
				if err != nil {
					return err
				}

				if len(work.Status.ResourceStatus.Manifests) != 1 {
					return fmt.Errorf("the size of resource status is not correct, expect to be 1 but got %d", len(work.Status.ResourceStatus.Manifests))
				}

				values := work.Status.ResourceStatus.Manifests[0].StatusFeedbacks.Values

				expectedValues := []workapiv1.FeedbackValue{
					{
						Name: "test",
						Value: workapiv1.FieldValue{
							Type:   workapiv1.String,
							String: new("testdata-updated"),
						},
					},
				}
				if !apiequality.Semantic.DeepEqual(values, expectedValues) {
					return fmt.Errorf("status feedback values are not correct, we got %v", values)
				}

				return nil
			}, eventuallyTimeout, eventuallyInterval).ShouldNot(HaveOccurred())
		})
	})

	Context("Server side apply strategy", func() {
		var object *unstructured.Unstructured

		BeforeEach(func() {
			object, _, err = util.NewDeployment(clusterName, "deploy1", "sa")
			Expect(err).ToNot(HaveOccurred())
			manifests = append(manifests, util.ToManifest(object))
		})

		It("deployed resource should be applied when work is updated", func(ctx SpecContext) {
			work.Spec.ManifestConfigs = []workapiv1.ManifestConfigOption{
				{
					ResourceIdentifier: workapiv1.ResourceIdentifier{
						Group:     "apps",
						Resource:  "deployments",
						Namespace: clusterName,
						Name:      "deploy1",
					},
					UpdateStrategy: &workapiv1.UpdateStrategy{
						Type: workapiv1.UpdateStrategyTypeServerSideApply,
					},
				},
			}

			work, err = hubWorkClient.WorkV1().ManifestWorks(clusterName).Create(ctx, work, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())

			util.AssertWorkCondition(work.Namespace, work.Name, hubWorkClient, workapiv1.WorkApplied, metav1.ConditionTrue,
				[]metav1.ConditionStatus{metav1.ConditionTrue}, eventuallyTimeout, eventuallyInterval)

			// update work
			err = unstructured.SetNestedField(object.Object, int64(3), "spec", "replicas")
			Eventually(func() error {
				updatedWork, err := hubWorkClient.WorkV1().ManifestWorks(clusterName).Get(ctx, work.Name, metav1.GetOptions{})
				if err != nil {
					return err
				}

				newWork := updatedWork.DeepCopy()
				newWork.Spec.Workload.Manifests[0] = util.ToManifest(object)

				pathBytes, err := util.NewWorkPatch(updatedWork, newWork)
				if err != nil {
					return err
				}

				_, err = hubWorkClient.WorkV1().ManifestWorks(clusterName).Patch(
					ctx, updatedWork.Name, types.MergePatchType, pathBytes, metav1.PatchOptions{})
				return err
			}, eventuallyTimeout, eventuallyInterval).ShouldNot(HaveOccurred())

			Eventually(func() error {
				deploy, err := spokeKubeClient.AppsV1().Deployments(clusterName).Get(ctx, "deploy1", metav1.GetOptions{})
				if err != nil {
					return err
				}

				if *deploy.Spec.Replicas != 3 {
					return fmt.Errorf("replicas should be updated to 3 but got %d", *deploy.Spec.Replicas)
				}

				return nil
			}, eventuallyTimeout, eventuallyInterval).ShouldNot(HaveOccurred())
		})

		It("should get conflict if a field is taken by another manager", func(ctx SpecContext) {
			work.Spec.ManifestConfigs = []workapiv1.ManifestConfigOption{
				{
					ResourceIdentifier: workapiv1.ResourceIdentifier{
						Group:     "apps",
						Resource:  "deployments",
						Namespace: clusterName,
						Name:      "deploy1",
					},
					UpdateStrategy: &workapiv1.UpdateStrategy{
						Type: workapiv1.UpdateStrategyTypeServerSideApply,
					},
				},
			}

			work, err = hubWorkClient.WorkV1().ManifestWorks(clusterName).Create(ctx, work, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())

			util.AssertWorkCondition(work.Namespace, work.Name, hubWorkClient, workapiv1.WorkApplied, metav1.ConditionTrue,
				[]metav1.ConditionStatus{metav1.ConditionTrue}, eventuallyTimeout, eventuallyInterval)

			// update deployment with another field manager
			err = unstructured.SetNestedField(object.Object, int64(2), "spec", "replicas")
			Expect(err).ToNot(HaveOccurred())
			patch, err := object.MarshalJSON()
			Expect(err).ToNot(HaveOccurred())
			_, err = spokeKubeClient.AppsV1().Deployments(clusterName).Patch(
				ctx, "deploy1", types.ApplyPatchType, patch, metav1.PatchOptions{Force: new(true), FieldManager: "test-integration"})
			Expect(err).ToNot(HaveOccurred())

			// Update deployment by work
			err = unstructured.SetNestedField(object.Object, int64(3), "spec", "replicas")
			Expect(err).ToNot(HaveOccurred())
			Eventually(func() error {
				updatedWork, err := hubWorkClient.WorkV1().ManifestWorks(clusterName).Get(ctx, work.Name, metav1.GetOptions{})
				if err != nil {
					return err
				}

				newWork := updatedWork.DeepCopy()
				newWork.Spec.Workload.Manifests[0] = util.ToManifest(object)

				pathBytes, err := util.NewWorkPatch(updatedWork, newWork)
				if err != nil {
					return err
				}

				_, err = hubWorkClient.WorkV1().ManifestWorks(clusterName).Patch(
					ctx, updatedWork.Name, types.MergePatchType, pathBytes, metav1.PatchOptions{})
				return err
			}, eventuallyTimeout, eventuallyInterval).ShouldNot(HaveOccurred())

			// Failed to apply due to conflict
			util.AssertWorkCondition(work.Namespace, work.Name, hubWorkClient, workapiv1.WorkApplied, metav1.ConditionFalse,
				[]metav1.ConditionStatus{metav1.ConditionFalse}, eventuallyTimeout, eventuallyInterval)

			// remove the replica field and apply should work
			unstructured.RemoveNestedField(object.Object, "spec", "replicas")
			Eventually(func() error {
				updatedWork, err := hubWorkClient.WorkV1().ManifestWorks(clusterName).Get(ctx, work.Name, metav1.GetOptions{})
				if err != nil {
					return err
				}

				newWork := updatedWork.DeepCopy()
				newWork.Spec.Workload.Manifests[0] = util.ToManifest(object)

				pathBytes, err := util.NewWorkPatch(updatedWork, newWork)
				if err != nil {
					return err
				}

				_, err = hubWorkClient.WorkV1().ManifestWorks(clusterName).Patch(
					ctx, updatedWork.Name, types.MergePatchType, pathBytes, metav1.PatchOptions{})
				return err
			}, eventuallyTimeout, eventuallyInterval).ShouldNot(HaveOccurred())

			util.AssertWorkCondition(work.Namespace, work.Name, hubWorkClient, workapiv1.WorkApplied, metav1.ConditionTrue,
				[]metav1.ConditionStatus{metav1.ConditionTrue}, eventuallyTimeout, eventuallyInterval)
		})

		It("two manifest works with different field manager", func(ctx SpecContext) {
			work.Spec.ManifestConfigs = []workapiv1.ManifestConfigOption{
				{
					ResourceIdentifier: workapiv1.ResourceIdentifier{
						Group:     "apps",
						Resource:  "deployments",
						Namespace: clusterName,
						Name:      "deploy1",
					},
					UpdateStrategy: &workapiv1.UpdateStrategy{
						Type: workapiv1.UpdateStrategyTypeServerSideApply,
					},
				},
			}

			work, err = hubWorkClient.WorkV1().ManifestWorks(clusterName).Create(ctx, work, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())

			util.AssertWorkCondition(work.Namespace, work.Name, hubWorkClient, workapiv1.WorkApplied, metav1.ConditionTrue,
				[]metav1.ConditionStatus{metav1.ConditionTrue}, eventuallyTimeout, eventuallyInterval)

			// Create another work with different fieldmanager
			objCopy := object.DeepCopy()
			// work1 does not want to own replica field
			unstructured.RemoveNestedField(objCopy.Object, "spec", "replicas")
			work1 := util.NewManifestWork(clusterName, "another", []workapiv1.Manifest{util.ToManifest(objCopy)})
			work1.Spec.ManifestConfigs = []workapiv1.ManifestConfigOption{
				{
					ResourceIdentifier: workapiv1.ResourceIdentifier{
						Group:     "apps",
						Resource:  "deployments",
						Namespace: clusterName,
						Name:      "deploy1",
					},
					UpdateStrategy: &workapiv1.UpdateStrategy{
						Type: workapiv1.UpdateStrategyTypeServerSideApply,
						ServerSideApply: &workapiv1.ServerSideApplyConfig{
							Force:        true,
							FieldManager: "work-agent-another",
						},
					},
				},
			}

			_, err = hubWorkClient.WorkV1().ManifestWorks(clusterName).Create(ctx, work1, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())

			util.AssertWorkCondition(work1.Namespace, work1.Name, hubWorkClient, workapiv1.WorkApplied, metav1.ConditionTrue,
				[]metav1.ConditionStatus{metav1.ConditionTrue}, eventuallyTimeout, eventuallyInterval)

			// Update deployment replica by work should work since this work still owns the replicas field
			err = unstructured.SetNestedField(object.Object, int64(3), "spec", "replicas")
			Expect(err).ToNot(HaveOccurred())
			Eventually(func() error {
				updatedWork, err := hubWorkClient.WorkV1().ManifestWorks(clusterName).Get(ctx, work.Name, metav1.GetOptions{})
				if err != nil {
					return err
				}

				newWork := updatedWork.DeepCopy()
				newWork.Spec.Workload.Manifests[0] = util.ToManifest(object)

				pathBytes, err := util.NewWorkPatch(updatedWork, newWork)
				if err != nil {
					return err
				}

				_, err = hubWorkClient.WorkV1().ManifestWorks(clusterName).Patch(
					ctx, updatedWork.Name, types.MergePatchType, pathBytes, metav1.PatchOptions{})
				return err
			}, eventuallyTimeout, eventuallyInterval).ShouldNot(HaveOccurred())

			// This should work since this work still own replicas
			util.AssertWorkCondition(work.Namespace, work.Name, hubWorkClient, workapiv1.WorkApplied, metav1.ConditionTrue,
				[]metav1.ConditionStatus{metav1.ConditionTrue}, eventuallyTimeout, eventuallyInterval)

			Eventually(func() error {
				deploy, err := spokeKubeClient.AppsV1().Deployments(clusterName).Get(ctx, "deploy1", metav1.GetOptions{})
				if err != nil {
					return err
				}

				if *deploy.Spec.Replicas != 3 {
					return fmt.Errorf("expected replica is not correct, got %d", *deploy.Spec.Replicas)
				}

				return nil
			}, eventuallyTimeout, eventuallyInterval).ShouldNot(HaveOccurred())

			// Update sa field will not work
			err = unstructured.SetNestedField(object.Object, "another-sa", "spec", "template", "spec", "serviceAccountName")
			Expect(err).ToNot(HaveOccurred())
			Eventually(func() error {
				updatedWork, err := hubWorkClient.WorkV1().ManifestWorks(clusterName).Get(ctx, work.Name, metav1.GetOptions{})
				if err != nil {
					return err
				}

				newWork := updatedWork.DeepCopy()
				newWork.Spec.Workload.Manifests[0] = util.ToManifest(object)

				pathBytes, err := util.NewWorkPatch(updatedWork, newWork)
				if err != nil {
					return err
				}

				_, err = hubWorkClient.WorkV1().ManifestWorks(clusterName).Patch(
					ctx, updatedWork.Name, types.MergePatchType, pathBytes, metav1.PatchOptions{})
				return err
			}, eventuallyTimeout, eventuallyInterval).ShouldNot(HaveOccurred())

			// This should work since this work still own replicas
			util.AssertWorkCondition(work.Namespace, work.Name, hubWorkClient, workapiv1.WorkApplied, metav1.ConditionFalse,
				[]metav1.ConditionStatus{metav1.ConditionFalse}, eventuallyTimeout, eventuallyInterval)
		})

		It("with delete options", func(ctx SpecContext) {
			work.Spec.ManifestConfigs = []workapiv1.ManifestConfigOption{
				{
					ResourceIdentifier: workapiv1.ResourceIdentifier{
						Group:     "apps",
						Resource:  "deployments",
						Namespace: clusterName,
						Name:      "deploy1",
					},
					UpdateStrategy: &workapiv1.UpdateStrategy{
						Type: workapiv1.UpdateStrategyTypeServerSideApply,
					},
				},
			}

			work, err = hubWorkClient.WorkV1().ManifestWorks(clusterName).Create(ctx, work, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())

			util.AssertWorkCondition(work.Namespace, work.Name, hubWorkClient, workapiv1.WorkApplied, metav1.ConditionTrue,
				[]metav1.ConditionStatus{metav1.ConditionTrue}, eventuallyTimeout, eventuallyInterval)

			// Create another work with different fieldmanager
			objCopy := object.DeepCopy()
			// work1 does not want to own replica field
			unstructured.RemoveNestedField(objCopy.Object, "spec", "replicas")
			work1 := util.NewManifestWork(clusterName, "another", []workapiv1.Manifest{util.ToManifest(objCopy)})
			work1.Spec.ManifestConfigs = []workapiv1.ManifestConfigOption{
				{
					ResourceIdentifier: workapiv1.ResourceIdentifier{
						Group:     "apps",
						Resource:  "deployments",
						Namespace: clusterName,
						Name:      "deploy1",
					},
					UpdateStrategy: &workapiv1.UpdateStrategy{
						Type: workapiv1.UpdateStrategyTypeServerSideApply,
						ServerSideApply: &workapiv1.ServerSideApplyConfig{
							Force:        true,
							FieldManager: "work-agent-another",
						},
					},
				},
			}

			_, err = hubWorkClient.WorkV1().ManifestWorks(clusterName).Create(ctx, work1, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())

			util.AssertWorkCondition(work1.Namespace, work1.Name, hubWorkClient, workapiv1.WorkApplied, metav1.ConditionTrue,
				[]metav1.ConditionStatus{metav1.ConditionTrue}, eventuallyTimeout, eventuallyInterval)

			Eventually(func() error {
				deploy, err := spokeKubeClient.AppsV1().Deployments(clusterName).Get(ctx, "deploy1", metav1.GetOptions{})
				if err != nil {
					return err
				}

				if len(deploy.OwnerReferences) != 2 {
					return fmt.Errorf("expected ownerrefs is not correct, got %v", deploy.OwnerReferences)
				}

				return nil
			}, eventuallyTimeout, eventuallyInterval).ShouldNot(HaveOccurred())

			// update deleteOption of the first work
			Eventually(func() error {
				updatedWork, err := hubWorkClient.WorkV1().ManifestWorks(clusterName).Get(ctx, work.Name, metav1.GetOptions{})
				if err != nil {
					return err
				}

				newWork := updatedWork.DeepCopy()
				newWork.Spec.DeleteOption = &workapiv1.DeleteOption{PropagationPolicy: workapiv1.DeletePropagationPolicyTypeOrphan}

				pathBytes, err := util.NewWorkPatch(updatedWork, newWork)
				if err != nil {
					return err
				}

				_, err = hubWorkClient.WorkV1().ManifestWorks(clusterName).Patch(
					ctx, updatedWork.Name, types.MergePatchType, pathBytes, metav1.PatchOptions{})
				return err
			}, eventuallyTimeout, eventuallyInterval).ShouldNot(HaveOccurred())

			Eventually(func() error {
				deploy, err := spokeKubeClient.AppsV1().Deployments(clusterName).Get(ctx, "deploy1", metav1.GetOptions{})
				if err != nil {
					return err
				}

				if len(deploy.OwnerReferences) != 1 {
					return fmt.Errorf("expected ownerrefs is not correct, got %v", deploy.OwnerReferences)
				}

				return nil
			}, eventuallyTimeout, eventuallyInterval).ShouldNot(HaveOccurred())
		})

		It("IgnoreField with onSpokeChange", func(ctx SpecContext) {
			work.Spec.ManifestConfigs = []workapiv1.ManifestConfigOption{
				{
					ResourceIdentifier: workapiv1.ResourceIdentifier{
						Group:     "apps",
						Resource:  "deployments",
						Namespace: clusterName,
						Name:      "deploy1",
					},
					UpdateStrategy: &workapiv1.UpdateStrategy{
						Type: workapiv1.UpdateStrategyTypeServerSideApply,
						ServerSideApply: &workapiv1.ServerSideApplyConfig{
							IgnoreFields: []workapiv1.IgnoreField{
								{
									Condition: workapiv1.IgnoreFieldsConditionOnSpokeChange,
									JSONPaths: []string{".spec.replicas"},
								},
							},
						},
					},
				},
			}

			work, err = hubWorkClient.WorkV1().ManifestWorks(clusterName).Create(ctx, work, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())

			util.AssertWorkCondition(work.Namespace, work.Name, hubWorkClient, workapiv1.WorkApplied, metav1.ConditionTrue,
				[]metav1.ConditionStatus{metav1.ConditionTrue}, eventuallyTimeout, eventuallyInterval)

			By("Update deployment replica to 2")
			Eventually(func() error {
				deploy, err := spokeKubeClient.AppsV1().Deployments(clusterName).Get(ctx, "deploy1", metav1.GetOptions{})
				if err != nil {
					return err
				}

				if _, ok := deploy.Annotations[workapiv1.ManifestConfigSpecHashAnnotationKey]; !ok {
					return fmt.Errorf("expected annotation %q not found", workapiv1.ManifestConfigSpecHashAnnotationKey)
				}

				deploy.Spec.Replicas = new(int32(2))
				_, err = spokeKubeClient.AppsV1().Deployments(clusterName).Update(ctx, deploy, metav1.UpdateOptions{})

				return err
			}, eventuallyTimeout, eventuallyInterval).ShouldNot(HaveOccurred())

			By("Update manifestwork with force apply to trigger a reconcile")
			Eventually(func() error {
				updatedWork, err := hubWorkClient.WorkV1().ManifestWorks(clusterName).Get(ctx, work.Name, metav1.GetOptions{})
				if err != nil {
					return err
				}

				newWork := updatedWork.DeepCopy()
				newWork.Spec.ManifestConfigs[0].UpdateStrategy.ServerSideApply.Force = true
				pathBytes, err := util.NewWorkPatch(updatedWork, newWork)
				if err != nil {
					return err
				}

				_, err = hubWorkClient.WorkV1().ManifestWorks(clusterName).Patch(
					ctx, updatedWork.Name, types.MergePatchType, pathBytes, metav1.PatchOptions{})
				return err
			}, eventuallyTimeout, eventuallyInterval).ShouldNot(HaveOccurred())

			util.AssertWorkCondition(work.Namespace, work.Name, hubWorkClient, workapiv1.WorkApplied, metav1.ConditionTrue,
				[]metav1.ConditionStatus{metav1.ConditionTrue}, eventuallyTimeout, eventuallyInterval)

			By("Deployment replicas should not be updated")
			Eventually(func() error {
				deploy, err := spokeKubeClient.AppsV1().Deployments(clusterName).Get(ctx, "deploy1", metav1.GetOptions{})
				if err != nil {
					return err
				}

				if _, ok := deploy.Annotations[workapiv1.ManifestConfigSpecHashAnnotationKey]; !ok {
					return fmt.Errorf("expected annotation %q not found", workapiv1.ManifestConfigSpecHashAnnotationKey)
				}

				if *deploy.Spec.Replicas != 2 {
					return fmt.Errorf("expected replicas %d, got %d", 2, *deploy.Spec.Replicas)
				}
				return err
			}, eventuallyTimeout, eventuallyInterval).ShouldNot(HaveOccurred())

			By("update manifestwork's deployment replica to 3")
			err = unstructured.SetNestedField(object.Object, int64(3), "spec", "replicas")
			Eventually(func() error {
				updatedWork, err := hubWorkClient.WorkV1().ManifestWorks(clusterName).Get(ctx, work.Name, metav1.GetOptions{})
				if err != nil {
					return err
				}

				newWork := updatedWork.DeepCopy()
				newWork.Spec.Workload.Manifests[0] = util.ToManifest(object)

				pathBytes, err := util.NewWorkPatch(updatedWork, newWork)
				if err != nil {
					return err
				}

				_, err = hubWorkClient.WorkV1().ManifestWorks(clusterName).Patch(
					ctx, updatedWork.Name, types.MergePatchType, pathBytes, metav1.PatchOptions{})
				return err
			}, eventuallyTimeout, eventuallyInterval).ShouldNot(HaveOccurred())

			Eventually(func() error {
				deploy, err := spokeKubeClient.AppsV1().Deployments(clusterName).Get(ctx, "deploy1", metav1.GetOptions{})
				if err != nil {
					return err
				}

				if *deploy.Spec.Replicas != 3 {
					return fmt.Errorf("replicas should be updated to 3 but got %d", *deploy.Spec.Replicas)
				}

				return nil
			}, eventuallyTimeout, eventuallyInterval).ShouldNot(HaveOccurred())
		})

		It("IgnoreField with onSpokePresent", func(ctx SpecContext) {
			work.Spec.ManifestConfigs = []workapiv1.ManifestConfigOption{
				{
					ResourceIdentifier: workapiv1.ResourceIdentifier{
						Group:     "apps",
						Resource:  "deployments",
						Namespace: clusterName,
						Name:      "deploy1",
					},
					UpdateStrategy: &workapiv1.UpdateStrategy{
						Type: workapiv1.UpdateStrategyTypeServerSideApply,
						ServerSideApply: &workapiv1.ServerSideApplyConfig{
							IgnoreFields: []workapiv1.IgnoreField{
								{
									Condition: workapiv1.IgnoreFieldsConditionOnSpokePresent,
									JSONPaths: []string{".spec.replicas"},
								},
							},
						},
					},
				},
			}

			work, err = hubWorkClient.WorkV1().ManifestWorks(clusterName).Create(ctx, work, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())

			util.AssertWorkCondition(work.Namespace, work.Name, hubWorkClient, workapiv1.WorkApplied, metav1.ConditionTrue,
				[]metav1.ConditionStatus{metav1.ConditionTrue}, eventuallyTimeout, eventuallyInterval)

			By("Update deployment replica to 2")
			Eventually(func() error {
				deploy, err := spokeKubeClient.AppsV1().Deployments(clusterName).Get(ctx, "deploy1", metav1.GetOptions{})
				if err != nil {
					return err
				}

				if _, ok := deploy.Annotations[workapiv1.ManifestConfigSpecHashAnnotationKey]; !ok {
					return fmt.Errorf("expected annotation %q not found", workapiv1.ManifestConfigSpecHashAnnotationKey)
				}

				deploy.Spec.Replicas = new(int32(2))
				_, err = spokeKubeClient.AppsV1().Deployments(clusterName).Update(ctx, deploy, metav1.UpdateOptions{})

				return err
			}, eventuallyTimeout, eventuallyInterval).ShouldNot(HaveOccurred())

			util.AssertWorkCondition(work.Namespace, work.Name, hubWorkClient, workapiv1.WorkApplied, metav1.ConditionTrue,
				[]metav1.ConditionStatus{metav1.ConditionTrue}, eventuallyTimeout, eventuallyInterval)

			By("update manifestwork's deployment replica to 3")
			err = unstructured.SetNestedField(object.Object, int64(3), "spec", "replicas")
			Eventually(func() error {
				updatedWork, err := hubWorkClient.WorkV1().ManifestWorks(clusterName).Get(ctx, work.Name, metav1.GetOptions{})
				if err != nil {
					return err
				}

				newWork := updatedWork.DeepCopy()
				newWork.Spec.Workload.Manifests[0] = util.ToManifest(object)

				pathBytes, err := util.NewWorkPatch(updatedWork, newWork)
				if err != nil {
					return err
				}

				_, err = hubWorkClient.WorkV1().ManifestWorks(clusterName).Patch(
					ctx, updatedWork.Name, types.MergePatchType, pathBytes, metav1.PatchOptions{})
				return err
			}, eventuallyTimeout, eventuallyInterval).ShouldNot(HaveOccurred())

			util.AssertWorkCondition(work.Namespace, work.Name, hubWorkClient, workapiv1.WorkApplied, metav1.ConditionTrue,
				[]metav1.ConditionStatus{metav1.ConditionTrue}, eventuallyTimeout, eventuallyInterval)

			By("Deployment replica should not be changed")
			Eventually(func() error {
				deploy, err := spokeKubeClient.AppsV1().Deployments(clusterName).Get(ctx, "deploy1", metav1.GetOptions{})
				if err != nil {
					return err
				}

				if *deploy.Spec.Replicas != 2 {
					return fmt.Errorf("replicas should be updated to 2 but got %d", *deploy.Spec.Replicas)
				}

				return nil
			}, eventuallyTimeout, eventuallyInterval).ShouldNot(HaveOccurred())
		})

		It("IgnoreField does not delete a spoke-managed field when the work is updated", func(ctx SpecContext) {
			// reproducer for https://github.com/open-cluster-management-io/ocm/issues/1785:
			// a field applied and owned by the work agent must survive a manifest update
			// when the field is ignored. With the removal-based implementation, server
			// side apply deleted the field because the payload omitted it while the work
			// agent owned it.
			//
			// Note: the field must remain solely owned by the work agent for the bug to
			// fire, so the test does not edit the object on the spoke — any spoke-side
			// write would make the writer a co-owner of the field and mask the deletion.
			cm := util.NewConfigmap(clusterName, "cm1", map[string]string{
				"managed-key":          "a",
				"controller-owned-key": "1",
			}, nil)
			cmObject, err := runtime.DefaultUnstructuredConverter.ToUnstructured(cm)
			Expect(err).ToNot(HaveOccurred())

			work.Spec.Workload.Manifests = []workapiv1.Manifest{
				util.ToManifest(&unstructured.Unstructured{Object: cmObject}),
			}
			work.Spec.ManifestConfigs = []workapiv1.ManifestConfigOption{
				{
					ResourceIdentifier: workapiv1.ResourceIdentifier{
						Resource:  "configmaps",
						Namespace: clusterName,
						Name:      "cm1",
					},
					UpdateStrategy: &workapiv1.UpdateStrategy{
						Type: workapiv1.UpdateStrategyTypeServerSideApply,
						ServerSideApply: &workapiv1.ServerSideApplyConfig{
							Force: true,
							IgnoreFields: []workapiv1.IgnoreField{
								{
									Condition:    workapiv1.IgnoreFieldsConditionOnSpokePresent,
									JSONPointers: []string{"/data/controller-owned-key"},
								},
							},
						},
					},
				},
			}

			work, err = hubWorkClient.WorkV1().ManifestWorks(clusterName).Create(
				ctx, work, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())

			util.AssertWorkCondition(work.Namespace, work.Name, hubWorkClient, workapiv1.WorkApplied,
				metav1.ConditionTrue, []metav1.ConditionStatus{metav1.ConditionTrue},
				eventuallyTimeout, eventuallyInterval)

			By("updating the managed key in the manifestwork")
			cmObject["data"].(map[string]interface{})["managed-key"] = "b"
			Eventually(func() error {
				updatedWork, err := hubWorkClient.WorkV1().ManifestWorks(clusterName).Get(
					ctx, work.Name, metav1.GetOptions{})
				if err != nil {
					return err
				}

				newWork := updatedWork.DeepCopy()
				newWork.Spec.Workload.Manifests[0] = util.ToManifest(&unstructured.Unstructured{Object: cmObject})

				pathBytes, err := util.NewWorkPatch(updatedWork, newWork)
				if err != nil {
					return err
				}

				_, err = hubWorkClient.WorkV1().ManifestWorks(clusterName).Patch(
					ctx, updatedWork.Name, types.MergePatchType, pathBytes, metav1.PatchOptions{})
				return err
			}, eventuallyTimeout, eventuallyInterval).ShouldNot(HaveOccurred())

			util.AssertWorkCondition(work.Namespace, work.Name, hubWorkClient, workapiv1.WorkApplied,
				metav1.ConditionTrue, []metav1.ConditionStatus{metav1.ConditionTrue},
				eventuallyTimeout, eventuallyInterval)

			By("the ignored field must survive and the managed key must be updated")
			Eventually(func() error {
				configMap, err := spokeKubeClient.CoreV1().ConfigMaps(clusterName).Get(
					ctx, "cm1", metav1.GetOptions{})
				if err != nil {
					return err
				}

				if _, ok := configMap.Data["controller-owned-key"]; !ok {
					return fmt.Errorf("controller-owned-key must survive the manifest update, data: %v",
						configMap.Data)
				}
				if configMap.Data["managed-key"] != "b" {
					return fmt.Errorf("managed-key should be updated to b, got %q", configMap.Data["managed-key"])
				}

				return nil
			}, eventuallyTimeout, eventuallyInterval).ShouldNot(HaveOccurred())
		})

		It("IgnoreField with JSONPointer onSpokePresent", func(ctx SpecContext) {
			work.Spec.ManifestConfigs = []workapiv1.ManifestConfigOption{
				{
					ResourceIdentifier: workapiv1.ResourceIdentifier{
						Group:     "apps",
						Resource:  "deployments",
						Namespace: clusterName,
						Name:      "deploy1",
					},
					UpdateStrategy: &workapiv1.UpdateStrategy{
						Type: workapiv1.UpdateStrategyTypeServerSideApply,
						ServerSideApply: &workapiv1.ServerSideApplyConfig{
							IgnoreFields: []workapiv1.IgnoreField{
								{
									Condition:    workapiv1.IgnoreFieldsConditionOnSpokePresent,
									JSONPointers: []string{"/spec/replicas"},
								},
							},
						},
					},
				},
			}

			work, err = hubWorkClient.WorkV1().ManifestWorks(clusterName).Create(ctx, work, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())

			util.AssertWorkCondition(work.Namespace, work.Name, hubWorkClient, workapiv1.WorkApplied, metav1.ConditionTrue,
				[]metav1.ConditionStatus{metav1.ConditionTrue}, eventuallyTimeout, eventuallyInterval)

			By("Update deployment replica to 2")
			Eventually(func() error {
				deploy, err := spokeKubeClient.AppsV1().Deployments(clusterName).Get(ctx, "deploy1", metav1.GetOptions{})
				if err != nil {
					return err
				}

				if _, ok := deploy.Annotations[workapiv1.ManifestConfigSpecHashAnnotationKey]; !ok {
					return fmt.Errorf("expected annotation %q not found", workapiv1.ManifestConfigSpecHashAnnotationKey)
				}

				deploy.Spec.Replicas = new(int32(2))
				_, err = spokeKubeClient.AppsV1().Deployments(clusterName).Update(ctx, deploy, metav1.UpdateOptions{})

				return err
			}, eventuallyTimeout, eventuallyInterval).ShouldNot(HaveOccurred())

			util.AssertWorkCondition(work.Namespace, work.Name, hubWorkClient, workapiv1.WorkApplied, metav1.ConditionTrue,
				[]metav1.ConditionStatus{metav1.ConditionTrue}, eventuallyTimeout, eventuallyInterval)

			By("update manifestwork's deployment replica to 3")
			err = unstructured.SetNestedField(object.Object, int64(3), "spec", "replicas")
			Eventually(func() error {
				updatedWork, err := hubWorkClient.WorkV1().ManifestWorks(clusterName).Get(ctx, work.Name, metav1.GetOptions{})
				if err != nil {
					return err
				}

				newWork := updatedWork.DeepCopy()
				newWork.Spec.Workload.Manifests[0] = util.ToManifest(object)

				pathBytes, err := util.NewWorkPatch(updatedWork, newWork)
				if err != nil {
					return err
				}

				_, err = hubWorkClient.WorkV1().ManifestWorks(clusterName).Patch(
					ctx, updatedWork.Name, types.MergePatchType, pathBytes, metav1.PatchOptions{})
				return err
			}, eventuallyTimeout, eventuallyInterval).ShouldNot(HaveOccurred())

			util.AssertWorkCondition(work.Namespace, work.Name, hubWorkClient, workapiv1.WorkApplied, metav1.ConditionTrue,
				[]metav1.ConditionStatus{metav1.ConditionTrue}, eventuallyTimeout, eventuallyInterval)

			By("Deployment replica should not be changed")
			Eventually(func() error {
				deploy, err := spokeKubeClient.AppsV1().Deployments(clusterName).Get(ctx, "deploy1", metav1.GetOptions{})
				if err != nil {
					return err
				}

				if *deploy.Spec.Replicas != 2 {
					return fmt.Errorf("replicas should be 2 but got %d", *deploy.Spec.Replicas)
				}

				return nil
			}, eventuallyTimeout, eventuallyInterval).ShouldNot(HaveOccurred())
		})

		It("IgnoreField with JQPathExpression to filter container ENV variable", func(ctx SpecContext) {
			// Create deployment with container that has JAVA_OPTS env var
			deployWithEnv := object.DeepCopy()
			err = unstructured.SetNestedSlice(deployWithEnv.Object, []interface{}{
				map[string]interface{}{
					"name":  "app",
					"image": "myapp:v1",
					"env": []interface{}{
						map[string]interface{}{
							"name":  "APP_ENV",
							"value": "production",
						},
						map[string]interface{}{
							"name":  "JAVA_OPTS",
							"value": "-Xmx512m",
						},
					},
				},
			}, "spec", "template", "spec", "containers")
			Expect(err).ToNot(HaveOccurred())

			work.Spec.Workload.Manifests = []workapiv1.Manifest{util.ToManifest(deployWithEnv)}
			work.Spec.ManifestConfigs = []workapiv1.ManifestConfigOption{
				{
					ResourceIdentifier: workapiv1.ResourceIdentifier{
						Group:     "apps",
						Resource:  "deployments",
						Namespace: clusterName,
						Name:      "deploy1",
					},
					UpdateStrategy: &workapiv1.UpdateStrategy{
						Type: workapiv1.UpdateStrategyTypeServerSideApply,
						ServerSideApply: &workapiv1.ServerSideApplyConfig{
							IgnoreFields: []workapiv1.IgnoreField{
								{
									Condition: workapiv1.IgnoreFieldsConditionOnSpokePresent,
									JQPathExpressions: []string{
										".spec.template.spec.containers[].env[] | select(.name == \"JAVA_OPTS\")",
									},
								},
							},
						},
					},
				},
			}

			work, err = hubWorkClient.WorkV1().ManifestWorks(clusterName).Create(ctx, work, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())

			util.AssertWorkCondition(work.Namespace, work.Name, hubWorkClient, workapiv1.WorkApplied, metav1.ConditionTrue,
				[]metav1.ConditionStatus{metav1.ConditionTrue}, eventuallyTimeout, eventuallyInterval)

			By("Verify deployment has both env vars after initial apply")
			Eventually(func() error {
				deploy, err := spokeKubeClient.AppsV1().Deployments(clusterName).Get(ctx, "deploy1", metav1.GetOptions{})
				if err != nil {
					return err
				}

				if len(deploy.Spec.Template.Spec.Containers) != 1 {
					return fmt.Errorf("expected 1 container, got %d", len(deploy.Spec.Template.Spec.Containers))
				}

				envVars := deploy.Spec.Template.Spec.Containers[0].Env
				if len(envVars) != 2 {
					return fmt.Errorf("expected 2 env vars on initial apply, got %d", len(envVars))
				}

				return nil
			}, eventuallyTimeout, eventuallyInterval).ShouldNot(HaveOccurred())

			By("Change JAVA_OPTS value on spoke side")
			Eventually(func() error {
				deploy, err := spokeKubeClient.AppsV1().Deployments(clusterName).Get(ctx, "deploy1", metav1.GetOptions{})
				if err != nil {
					return err
				}

				if _, ok := deploy.Annotations[workapiv1.ManifestConfigSpecHashAnnotationKey]; !ok {
					return fmt.Errorf("expected annotation %q not found", workapiv1.ManifestConfigSpecHashAnnotationKey)
				}

				for i, env := range deploy.Spec.Template.Spec.Containers[0].Env {
					if env.Name == "JAVA_OPTS" {
						deploy.Spec.Template.Spec.Containers[0].Env[i].Value = "-Xmx1024m"
						break
					}
				}
				_, err = spokeKubeClient.AppsV1().Deployments(clusterName).Update(ctx, deploy, metav1.UpdateOptions{})
				return err
			}, eventuallyTimeout, eventuallyInterval).ShouldNot(HaveOccurred())

			util.AssertWorkCondition(work.Namespace, work.Name, hubWorkClient, workapiv1.WorkApplied, metav1.ConditionTrue,
				[]metav1.ConditionStatus{metav1.ConditionTrue}, eventuallyTimeout, eventuallyInterval)

			By("Update manifestwork to change JAVA_OPTS value")
			err = unstructured.SetNestedSlice(deployWithEnv.Object, []interface{}{
				map[string]interface{}{
					"name":  "app",
					"image": "myapp:v1",
					"env": []interface{}{
						map[string]interface{}{
							"name":  "APP_ENV",
							"value": "production",
						},
						map[string]interface{}{
							"name":  "JAVA_OPTS",
							"value": "-Xmx2048m",
						},
					},
				},
			}, "spec", "template", "spec", "containers")
			Expect(err).ToNot(HaveOccurred())

			Eventually(func() error {
				updatedWork, err := hubWorkClient.WorkV1().ManifestWorks(clusterName).Get(ctx, work.Name, metav1.GetOptions{})
				if err != nil {
					return err
				}

				newWork := updatedWork.DeepCopy()
				newWork.Spec.Workload.Manifests[0] = util.ToManifest(deployWithEnv)

				pathBytes, err := util.NewWorkPatch(updatedWork, newWork)
				if err != nil {
					return err
				}

				_, err = hubWorkClient.WorkV1().ManifestWorks(clusterName).Patch(
					ctx, updatedWork.Name, types.MergePatchType, pathBytes, metav1.PatchOptions{})
				return err
			}, eventuallyTimeout, eventuallyInterval).ShouldNot(HaveOccurred())

			util.AssertWorkCondition(work.Namespace, work.Name, hubWorkClient, workapiv1.WorkApplied, metav1.ConditionTrue,
				[]metav1.ConditionStatus{metav1.ConditionTrue}, eventuallyTimeout, eventuallyInterval)

			By("JAVA_OPTS should remain at spoke value (-Xmx1024m), not updated to hub value (-Xmx2048m)")
			Eventually(func() error {
				deploy, err := spokeKubeClient.AppsV1().Deployments(clusterName).Get(ctx, "deploy1", metav1.GetOptions{})
				if err != nil {
					return err
				}

				envVars := deploy.Spec.Template.Spec.Containers[0].Env
				if len(envVars) != 2 {
					return fmt.Errorf("expected 2 env vars, got %d", len(envVars))
				}

				var javaOptsValue string
				for _, env := range envVars {
					if env.Name == "JAVA_OPTS" {
						javaOptsValue = env.Value
						break
					}
				}

				if javaOptsValue != "-Xmx1024m" {
					return fmt.Errorf("JAVA_OPTS should be -Xmx1024m (spoke value), got %s", javaOptsValue)
				}

				return nil
			}, eventuallyTimeout, eventuallyInterval).ShouldNot(HaveOccurred())
		})

		It("IgnoreField with invalid JQPathExpression should fail with AppliedManifestSSAIgnoreFieldError", func(ctx SpecContext) {
			work.Spec.ManifestConfigs = []workapiv1.ManifestConfigOption{
				{
					ResourceIdentifier: workapiv1.ResourceIdentifier{
						Group:     "apps",
						Resource:  "deployments",
						Namespace: clusterName,
						Name:      "deploy1",
					},
					UpdateStrategy: &workapiv1.UpdateStrategy{
						Type: workapiv1.UpdateStrategyTypeServerSideApply,
						ServerSideApply: &workapiv1.ServerSideApplyConfig{
							IgnoreFields: []workapiv1.IgnoreField{
								{
									Condition: workapiv1.IgnoreFieldsConditionOnSpokePresent,
									JQPathExpressions: []string{
										".spec.containers[] | invalid syntax here",
									},
								},
							},
						},
					},
				},
			}

			work, err = hubWorkClient.WorkV1().ManifestWorks(clusterName).Create(ctx, work, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())

			util.AssertWorkCondition(work.Namespace, work.Name, hubWorkClient, workapiv1.WorkApplied, metav1.ConditionFalse,
				[]metav1.ConditionStatus{metav1.ConditionFalse}, eventuallyTimeout, eventuallyInterval)

			By("Verify manifest condition has AppliedManifestSSAIgnoreFieldError reason")
			Eventually(func() error {
				appliedWork, err := hubWorkClient.WorkV1().ManifestWorks(clusterName).Get(ctx, work.Name, metav1.GetOptions{})
				if err != nil {
					return err
				}

				if len(appliedWork.Status.ResourceStatus.Manifests) == 0 {
					return fmt.Errorf("no manifest conditions found")
				}

				manifestConditions := appliedWork.Status.ResourceStatus.Manifests[0].Conditions
				for _, cond := range manifestConditions {
					if cond.Type == workapiv1.ManifestApplied {
						if cond.Reason != workapiv1.AppliedManifestSSAIgnoreFieldError {
							return fmt.Errorf("expected reason %s, got %s",
								workapiv1.AppliedManifestSSAIgnoreFieldError, cond.Reason)
						}
						if cond.Status != metav1.ConditionFalse {
							return fmt.Errorf("expected status False, got %s", cond.Status)
						}
						return nil
					}
				}

				return fmt.Errorf("ManifestApplied condition not found in manifest conditions: %v", manifestConditions)
			}, eventuallyTimeout, eventuallyInterval).ShouldNot(HaveOccurred())
		})
	})

	It("should not increase the workload generation when nothing changes", func(ctx SpecContext) {
		nestedWorkNamespace := "default"
		nestedWorkName := fmt.Sprintf("nested-work-%s", rand.String(5))

		cm := util.NewConfigmap(nestedWorkNamespace, "cm-test", map[string]string{"a": "b"}, []string{})
		nestedWork := util.NewManifestWork(nestedWorkNamespace, nestedWorkName, []workapiv1.Manifest{util.ToManifest(cm)})
		nestedWork.TypeMeta = metav1.TypeMeta{
			APIVersion: "work.open-cluster-management.io/v1",
			Kind:       "ManifestWork",
		}

		work := util.NewManifestWork(clusterName, workName, []workapiv1.Manifest{util.ToManifest(nestedWork)})
		work.Spec.ManifestConfigs = []workapiv1.ManifestConfigOption{
			{
				ResourceIdentifier: workapiv1.ResourceIdentifier{
					Group:     "work.open-cluster-management.io",
					Resource:  "manifestworks",
					Namespace: nestedWorkNamespace,
					Name:      nestedWorkName,
				},
				UpdateStrategy: &workapiv1.UpdateStrategy{
					Type: workapiv1.UpdateStrategyTypeServerSideApply,
					ServerSideApply: &workapiv1.ServerSideApplyConfig{
						Force: true,
					},
				},
			},
		}
		_, err = hubWorkClient.WorkV1().ManifestWorks(clusterName).Create(ctx, work, metav1.CreateOptions{})
		Expect(err).ToNot(HaveOccurred())

		// make sure the nested work is created
		Eventually(func() error {
			_, err := spokeWorkClient.WorkV1().ManifestWorks(nestedWorkNamespace).Get(ctx, nestedWorkName, metav1.GetOptions{})
			if err != nil {
				return err
			}

			return nil
		}, eventuallyTimeout, eventuallyInterval).ShouldNot(HaveOccurred())

		// make sure the nested work is not updated
		Consistently(func() error {
			nestedWork, err := spokeWorkClient.WorkV1().ManifestWorks(nestedWorkNamespace).Get(ctx, nestedWorkName, metav1.GetOptions{})
			if err != nil {
				return err
			}

			if nestedWork.Generation != 1 {
				return fmt.Errorf("nested work generation is changed to %d", nestedWork.Generation)
			}

			return nil
		}, eventuallyTimeout*3, eventuallyInterval*3).Should(BeNil())
	})

	Context("wildcard to filter all resources", func() {
		BeforeEach(func(ctx SpecContext) {
			cm1 := util.NewConfigmap(clusterName, "cm1",
				map[string]string{"test1": "testdata", "test2": "test2"}, []string{})
			_, err := spokeKubeClient.CoreV1().ConfigMaps(clusterName).Create(ctx, cm1, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())
			manifests = append(manifests, util.ToManifest(cm1))

			cm2 := util.NewConfigmap(clusterName, "cm2",
				map[string]string{"test1": "testdata", "test2": "test2"}, []string{})
			_, err = spokeKubeClient.CoreV1().ConfigMaps(clusterName).Create(ctx, cm2, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())
			manifests = append(manifests, util.ToManifest(cm2))
		})

		AfterEach(func(ctx SpecContext) {
			err := spokeKubeClient.CoreV1().ConfigMaps(clusterName).Delete(ctx, "cm1", metav1.DeleteOptions{})
			Expect(err).ToNot(HaveOccurred())
			err = spokeKubeClient.CoreV1().ConfigMaps(clusterName).Delete(ctx, "cm2", metav1.DeleteOptions{})
			Expect(err).ToNot(HaveOccurred())
		})

		It("read cms from the cluster", func(ctx SpecContext) {
			work.Spec.ManifestConfigs = []workapiv1.ManifestConfigOption{
				{
					ResourceIdentifier: workapiv1.ResourceIdentifier{
						Resource:  "configmaps",
						Namespace: "*",
						Name:      "*",
					},
					UpdateStrategy: &workapiv1.UpdateStrategy{
						Type: workapiv1.UpdateStrategyTypeReadOnly,
					},
					FeedbackRules: []workapiv1.FeedbackRule{
						{
							Type: workapiv1.JSONPathsType,
							JsonPaths: []workapiv1.JsonPath{
								{
									Name: "test1",
									Path: ".data.test1",
								},
							},
						},
					},
				},
				{
					ResourceIdentifier: workapiv1.ResourceIdentifier{
						Resource:  "configmaps",
						Namespace: "*",
						Name:      "cm*",
					},
					UpdateStrategy: &workapiv1.UpdateStrategy{
						Type: workapiv1.UpdateStrategyTypeReadOnly,
					},
					FeedbackRules: []workapiv1.FeedbackRule{
						{
							Type: workapiv1.JSONPathsType,
							JsonPaths: []workapiv1.JsonPath{
								{
									Name: "test2",
									Path: ".data.test2",
								},
							},
						},
					},
				},
			}

			work, err = hubWorkClient.WorkV1().ManifestWorks(clusterName).Create(ctx, work, metav1.CreateOptions{})
			Expect(err).ToNot(HaveOccurred())

			util.AssertWorkCondition(work.Namespace, work.Name, hubWorkClient, workapiv1.WorkApplied, metav1.ConditionTrue,
				[]metav1.ConditionStatus{metav1.ConditionTrue, metav1.ConditionTrue}, eventuallyTimeout, eventuallyInterval)

			By("get configmap values from the work")
			Eventually(func() error {
				work, err = hubWorkClient.WorkV1().ManifestWorks(clusterName).Get(ctx, work.Name, metav1.GetOptions{})
				if err != nil {
					return err
				}

				if len(work.Status.ResourceStatus.Manifests) != 2 {
					return fmt.Errorf("the size of resource status is not correct, expect to be 2 but got %d", len(work.Status.ResourceStatus.Manifests))
				}

				expectedValues := []workapiv1.FeedbackValue{
					{
						Name: "test1",
						Value: workapiv1.FieldValue{
							Type:   workapiv1.String,
							String: new("testdata"),
						},
					},
				}
				for _, manifest := range work.Status.ResourceStatus.Manifests {
					if !apiequality.Semantic.DeepEqual(manifest.StatusFeedbacks.Values, expectedValues) {
						return fmt.Errorf("status feedback values are not correct, we got %v", manifest.StatusFeedbacks.Values)
					}
				}

				return nil
			}, eventuallyTimeout, eventuallyInterval).ShouldNot(HaveOccurred())

			By("update configmap")
			Eventually(func() error {
				cmName := []string{"cm1", "cm2"}
				for _, name := range cmName {
					cm, err := spokeKubeClient.CoreV1().ConfigMaps(clusterName).Get(ctx, name, metav1.GetOptions{})
					if err != nil {
						return err
					}

					cm.Data["test1"] = "testdata-updated"

					_, err = spokeKubeClient.CoreV1().ConfigMaps(clusterName).Update(ctx, cm, metav1.UpdateOptions{})
					if err != nil {
						return err
					}
				}
				return nil
			}, eventuallyTimeout, eventuallyInterval).ShouldNot(HaveOccurred())

			By("get updated configmap values from the work")
			Eventually(func() error {
				work, err = hubWorkClient.WorkV1().ManifestWorks(clusterName).Get(ctx, work.Name, metav1.GetOptions{})
				if err != nil {
					return err
				}

				if len(work.Status.ResourceStatus.Manifests) != 2 {
					return fmt.Errorf("the size of resource status is not correct, expect to be 2 but got %d", len(work.Status.ResourceStatus.Manifests))
				}

				expectedValues := []workapiv1.FeedbackValue{
					{
						Name: "test1",
						Value: workapiv1.FieldValue{
							Type:   workapiv1.String,
							String: new("testdata-updated"),
						},
					},
				}
				for _, manifest := range work.Status.ResourceStatus.Manifests {
					if !apiequality.Semantic.DeepEqual(manifest.StatusFeedbacks.Values, expectedValues) {
						return fmt.Errorf("status feedback values are not correct, we got %v", manifest.StatusFeedbacks.Values)
					}
				}

				return nil
			}, eventuallyTimeout, eventuallyInterval).ShouldNot(HaveOccurred())
		})
	})
})
