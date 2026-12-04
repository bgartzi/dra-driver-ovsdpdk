/*
 * Copyright 2026 Red Hat, Inc.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package operator

import (
	"context"
	"fmt"
	"maps"
	"slices"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	nmshared "github.com/nmstate/kubernetes-nmstate/api/shared"
	nmv1 "github.com/nmstate/kubernetes-nmstate/api/v1"
	nmv1beta1 "github.com/nmstate/kubernetes-nmstate/api/v1beta1"

	ovsdpdkdrav1alpha1 "github.com/k8snetworkplumbingwg/dra-driver-ovsdpdk/pkg/api/ovsdpdkdra/v1alpha1"
	ovsdpdkoperatorv1alpha1 "github.com/k8snetworkplumbingwg/dra-driver-ovsdpdk/pkg/api/ovsdpdkoperator/v1alpha1"

	"github.com/k8snetworkplumbingwg/dra-driver-ovsdpdk/pkg/consts"
	nmstateutil "github.com/k8snetworkplumbingwg/dra-driver-ovsdpdk/pkg/nmstate"
)

type OvsDpdkBridgeBindingController struct {
	client.Client
	log                klog.Logger
	draDriverNamespace string
}

func NewOvsDpdkBridgeBindingController(
	c client.Client,
	draDriverNamespace string,
) *OvsDpdkBridgeBindingController {
	return &OvsDpdkBridgeBindingController{
		Client:             c,
		log:                klog.Background().WithName("OvsDpdkBridgeBindingController"),
		draDriverNamespace: draDriverNamespace,
	}
}

// nmstate's
// +kubebuilder:rbac:groups=nmstate.io,resources=nodenetworkconfigurationpolicies,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=nmstate.io,resources=nodenetworkconfigurationenactments,verbs=get;list;watch
// Our own
// +kubebuilder:rbac:groups=ovsdpdk.k8snetworkplumbingwg.io,resources=ovsdpdkbridgebindings,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=ovsdpdk.k8snetworkplumbingwg.io,resources=ovsdpdkbridgebindings/finalizers,verbs=update
// +kubebuilder:rbac:groups=ovsdpdk.k8snetworkplumbingwg.io,resources=ovsdpdkbridgebindings/status,verbs=update
// +kubebuilder:rbac:groups=ovsdpdk.k8snetworkplumbingwg.io,resources=ovsdpdkresourcepolicies,verbs=get;watch;create;update;patch;delete

func (r *OvsDpdkBridgeBindingController) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	_ = r.log.WithValues("ovsdpdkbridgebinding", req.NamespacedName)
	r.log.Info("a bb is on its way: %s", req.NamespacedName)

	shouldBeAbsent := false

	bb := &ovsdpdkoperatorv1alpha1.OvsDpdkBridgeBinding{}
	if err := r.Get(ctx, req.NamespacedName, bb); err != nil {
		if apierrors.IsNotFound(err) {
			r.log.Info("bb not found", "name", req.Name)
			return ctrl.Result{}, nil
		}
		r.log.Error(err, "Failed to get bb", "name", req.Name)
		return ctrl.Result{}, err
	}

	if bb.DeletionTimestamp != nil {
		r.log.Info("bb deletion going on...", "name", req.Name)
		shouldBeAbsent = true
	}

	if !shouldBeAbsent {
		if err := r.addBbFinalizers(ctx, bb); err != nil {
			r.log.Error(err, "can't apply finalizers to the bb", "name", req.Name)
			return ctrl.Result{}, err
		}
	}

	nncp, err := r.applyNncp(ctx, bb, shouldBeAbsent)
	if err != nil {
		r.log.Error(err, "can't create NNCP", "name", req.Name)
		return ctrl.Result{}, err
	}

	if err := r.applyOvsDpdkResourcePolicies(ctx, bb, shouldBeAbsent); err != nil {
		r.log.Error(err, "can't create OvsDpdkResourcePolicy", "name", req.Name)
		return ctrl.Result{}, err
	}

	if err := r.reconcileStatus(ctx, bb, nncp, shouldBeAbsent); err != nil {
		return ctrl.Result{}, err
	}

	return ctrl.Result{}, nil
}

func (r *OvsDpdkBridgeBindingController) SetupWithManager(mgr ctrl.Manager) error {
	r.log.Info("setting up operator config controller")
	return ctrl.NewControllerManagedBy(mgr).
		For(&ovsdpdkoperatorv1alpha1.OvsDpdkBridgeBinding{}).
		Owns(&nmv1.NodeNetworkConfigurationPolicy{}).
		Owns(&ovsdpdkdrav1alpha1.OvsDpdkResourcePolicy{}).
		Complete(r)
}

func (r *OvsDpdkBridgeBindingController) addBbFinalizers(
	ctx context.Context,
	bb *ovsdpdkoperatorv1alpha1.OvsDpdkBridgeBinding,
) error {
	if controllerutil.ContainsFinalizer(bb, consts.BridgeCleanupFinalizer) {
		return nil
	}

	gvk := ovsdpdkoperatorv1alpha1.GroupVersion.WithKind("OvsDpdkBridgeBinding")
	patch := &unstructured.Unstructured{}
	patch.SetGroupVersionKind(gvk)
	patch.SetName(bb.GetName())
	patch.SetNamespace(bb.GetNamespace())
	patch.SetFinalizers([]string{consts.BridgeCleanupFinalizer})

	return r.Patch(
		ctx,
		patch,
		client.Apply,
		client.FieldOwner("ovsdpdk-bridge-binding-controller"),
		client.ForceOwnership,
	)
}

func (r *OvsDpdkBridgeBindingController) rmBbFinalizers(
	ctx context.Context,
	bb *ovsdpdkoperatorv1alpha1.OvsDpdkBridgeBinding,
) error {
	if controllerutil.RemoveFinalizer(bb, consts.BridgeCleanupFinalizer) {
		if err := r.Update(ctx, bb); err != nil {
			r.log.Error(err, "could not remove finalizer", "bb", bb.Name)
			return err
		}
	}

	return nil
}

func (r *OvsDpdkBridgeBindingController) applyNncp(
	ctx context.Context,
	bb *ovsdpdkoperatorv1alpha1.OvsDpdkBridgeBinding,
	removeConnections bool,
) (k8stypes.NamespacedName, error) {
	nncpRender := nmstateutil.RenderNNCPFromBB(bb, removeConnections)
	nncpRender.SetGroupVersionKind(nmv1.GroupVersion.WithKind("NodeNetworkConfigurationPolicy"))
	nncpRef := client.ObjectKeyFromObject(nncpRender)

	nncpApplied := &nmv1.NodeNetworkConfigurationPolicy{}
	if err := r.Get(ctx, nncpRef, nncpApplied); err != nil && !apierrors.IsNotFound(err) {
		return k8stypes.NamespacedName{}, fmt.Errorf("can't retrieve currently applied NNCP %s: %w", nncpRef.Name, err)
	}

	//r.log.Info("wtfv1-applied:", "nncp", string(nncpApplied.Spec.DesiredState.Raw))
	//r.log.Info("wtfv2-applied:", "nncp", string(nncpRender.Spec.DesiredState.Raw))
	if slices.Equal(nncpApplied.Spec.DesiredState.Raw, nncpRender.Spec.DesiredState.Raw) {
		r.log.Info("nncp %s with the same desired state exists, skipping re-creation", nncpRef.Name)
		return nncpRef, nil
	}
	r.log.Info("nncp desired state mismatch", nncpRef.Name)

	if err := controllerutil.SetControllerReference(bb, nncpRender, r.Scheme()); err != nil {
		return k8stypes.NamespacedName{}, fmt.Errorf("failed to set controller reference on NNCP %s: %w", nncpRender.GetName(), err)
	}
	r.log.Info("applying NNCP", "name", nncpRender.GetName(), "bridge-removal", removeConnections)

	nncpRender.SetManagedFields(nil)
	nncpRender.SetResourceVersion("")
	if err := r.Patch(
		ctx,
		nncpRender.DeepCopy(),
		client.Apply,
		client.FieldOwner("ovsdpdk-bridge-binding-controller"),
		client.ForceOwnership,
	); err != nil {
		return k8stypes.NamespacedName{}, fmt.Errorf("failed to apply NNCP %s: %w", nncpRender.GetName(), err)
	}

	return nncpRef, nil
}

func (r *OvsDpdkBridgeBindingController) applyOvsDpdkResourcePolicies(
	ctx context.Context,
	bb *ovsdpdkoperatorv1alpha1.OvsDpdkBridgeBinding,
	removePolicy bool,
) error {
	policyRef := resourcePolicyNamespacedName(bb, r.draDriverNamespace)
	desiredPolicy := &ovsdpdkdrav1alpha1.OvsDpdkResourcePolicy{
		TypeMeta: metav1.TypeMeta{
			APIVersion: ovsdpdkdrav1alpha1.GroupVersion.String(),
			Kind:       "OvsDpdkResourcePolicy",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      policyRef.Name,
			Namespace: policyRef.Namespace,
		},
		Spec: ovsdpdkdrav1alpha1.OvsDpdkResourcePolicySpec{
			NodeSelector: mapToNodeSelector(bb.Spec.NodeSelector),
			Bridges: []ovsdpdkdrav1alpha1.BridgeSpec{
				// TODO: topologyresource
				{Name: bb.Spec.BridgeName, Mtu: int(bb.Spec.Mtu)},
			},
		},
	}

	appliedPolicy := &ovsdpdkdrav1alpha1.OvsDpdkResourcePolicy{}
	err := r.Get(ctx, policyRef, appliedPolicy)
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}

	if removePolicy {
		err := r.Delete(ctx, desiredPolicy)
		if err != nil && !apierrors.IsNotFound(err) {
			return err
		}
		return nil
	}

	if desiredPolicy.Spec.NodeSelector == appliedPolicy.Spec.NodeSelector &&
		len(desiredPolicy.Spec.Bridges) == len(appliedPolicy.Spec.Bridges) &&
		desiredPolicy.Spec.Bridges[0].Name == appliedPolicy.Spec.Bridges[0].Name &&
		desiredPolicy.Spec.Bridges[0].Mtu == appliedPolicy.Spec.Bridges[0].Mtu {
		return nil
	}

	if err := controllerutil.SetControllerReference(bb, desiredPolicy, r.Scheme()); err != nil {
		return k8stypes.NamespacedName{}, fmt.Errorf("failed to set controller reference on resourcepolicy %s: %w", desiredPolicy.GetName(), err)
	}

	return r.Patch(
		ctx,
		desiredPolicy,
		client.Apply,
		client.FieldOwner("ovsdpdk-bridge-binding-controller"),
		client.ForceOwnership,
	)
}

func (r *OvsDpdkBridgeBindingController) reconcileStatus(
	ctx context.Context,
	bb *ovsdpdkoperatorv1alpha1.OvsDpdkBridgeBinding,
	nncpRef k8stypes.NamespacedName,
	removeConnections bool,
) error {
	nncp := &nmv1.NodeNetworkConfigurationPolicy{}
	err := r.Get(ctx, nncpRef, nncp)
	if err != nil {
		r.log.Error(err, "failed to read nncp", nncpRef, "bb", bb.Name)
		return err
	}
	nncpDesired := nmstateutil.RenderNNCPFromBB(bb, removeConnections)
	nncpIsDesired := slices.Equal(nncp.Spec.DesiredState.Raw, nncpDesired.Spec.DesiredState.Raw)

	r.log.Info("read created nncp", "generation", nncp.Generation, "desired spec", nncpDesired)
	enactmentsAreUpToDate := false
	if nncpIsDesired {
		nnces := &nmv1beta1.NodeNetworkConfigurationEnactmentList{}
		if err = r.List(
			ctx,
			nnces,
			client.MatchingLabels{
				nmshared.EnactmentPolicyLabel: nncp.Name,
			},
		); err != nil {
			r.log.Error(err, "failed to read nnces for nncp", nncp, "bb", bb.Name)
			return err
		}

		enactmentsAreUpToDate = len(nnces.Items) > 0
		if !enactmentsAreUpToDate {
			r.log.Info("enactments were not created yet")
		}
		for _, nnce := range nnces.Items {
			r.log.Info("going through nnces", "nncp-generation", nncp.Generation, "nnce-status", nnce.Status.PolicyGeneration, "nnce-gen", nnce.Generation)
			if nncp.Generation > nnce.Status.PolicyGeneration {
				enactmentsAreUpToDate = false
				r.log.Info("at least one enactment is not up to date", nncp.Name, "bb", bb.Name)
				break
			}
		}
	}

	nncpAvailable := nncp.Status.Conditions.Find(nmshared.NodeNetworkConfigurationPolicyConditionAvailable)
	nncpDegraded := nncp.Status.Conditions.Find(nmshared.NodeNetworkConfigurationPolicyConditionDegraded)
	nncpProgressing := nncp.Status.Conditions.Find(nmshared.NodeNetworkConfigurationPolicyConditionProgressing)
	nncpIgnored := nncp.Status.Conditions.Find(nmshared.NodeNetworkConfigurationPolicyConditionIgnored)

	if !nncpIsDesired || !enactmentsAreUpToDate || nmstateutil.ConditionReached(nncpProgressing) {
		r.log.Info("status progressing status", "nncp", nncp.Name, "bb", bb.Name, "bridge-removal", removeConnections)
		if removeConnections {
			return r.updateBBStatus(
				ctx,
				bb,
				ovsdpdkoperatorv1alpha1.OvsDpdkBridgeBindingConditionRemoving,
				"OIDOCOCINA",
				"limpiando este lio... quien le ha dado leche a ese intolerante a la lactosa???",
			)
		}
		return r.updateBBStatus(
			ctx,
			bb,
			ovsdpdkoperatorv1alpha1.OvsDpdkBridgeBindingConditionProgressing,
			"OIDOCOCINA",
			"ya voy macho...",
		)
	} else if nmstateutil.ConditionReached(nncpDegraded) ||
		nmstateutil.ConditionReached(nncpIgnored) {
		r.log.Info("setting degraded status", "nncp", nncp.Name, "bb", bb.Name)
		return r.updateBBStatus(
			ctx,
			bb,
			ovsdpdkoperatorv1alpha1.OvsDpdkBridgeBindingConditionDegraded,
			"NOQUEDAHELADO",
			"imposible, vuelva a intentarlo mas tarde",
		)
	} else if !nmstateutil.ConditionReached(nncpAvailable) {
		if err := r.updateBBStatus(
			ctx,
			bb,
			"Unknown",
			"No se",
			"no bien algo jeje",
		); err != nil {
			r.log.Error(err, "could not set unknown condition status", "bb", bb.Name)
		}
		return fmt.Errorf("unknown nmstate nncp state")
	}

	r.log.Info("nncp condition is available", nncp.Name, "bb", bb.Name)
	if !removeConnections {
		r.log.Info("setting available status", "nncp", nncp.Name, "bb", bb.Name)
		return r.updateBBStatus(
			ctx,
			bb,
			ovsdpdkoperatorv1alpha1.OvsDpdkBridgeBindingConditionAvailable,
			"PALANTE",
			"todo bien",
		)
	}

	// r.log.Info("removing", "nncp", nncp.Name, "bb", bb.Name)
	// if err := r.Delete(
	// 	ctx,
	// 	&nmv1.NodeNetworkConfigurationPolicy{
	// 		ObjectMeta: metav1.ObjectMeta{
	// 			Namespace: nncpRef.Namespace,
	// 			Name:      nncpRef.Name,
	// 		},
	// 	},
	// ); err != nil {
	// 	r.log.Error(err, "could not delete nncp", "nncp", nncp.Name, "bb", bb.Name)
	// 	return err
	// }

	r.log.Info("removing finalizer", "bb", bb.Name)
	return r.rmBbFinalizers(ctx, bb)
}

func (r *OvsDpdkBridgeBindingController) updateBBStatus(
	ctx context.Context,
	bb *ovsdpdkoperatorv1alpha1.OvsDpdkBridgeBinding,
	status string,
	reason string,
	message string,
) error {
	degradedStatus := metav1.ConditionUnknown
	progressingStatus := metav1.ConditionUnknown
	removingStatus := metav1.ConditionUnknown
	availableStatus := metav1.ConditionUnknown
	switch status {
	case ovsdpdkoperatorv1alpha1.OvsDpdkBridgeBindingConditionAvailable:
		degradedStatus = metav1.ConditionFalse
		progressingStatus = metav1.ConditionFalse
		removingStatus = metav1.ConditionFalse
		availableStatus = metav1.ConditionTrue
	case ovsdpdkoperatorv1alpha1.OvsDpdkBridgeBindingConditionProgressing:
		degradedStatus = metav1.ConditionFalse
		progressingStatus = metav1.ConditionTrue
		removingStatus = metav1.ConditionFalse
		availableStatus = metav1.ConditionFalse
	case ovsdpdkoperatorv1alpha1.OvsDpdkBridgeBindingConditionRemoving:
		degradedStatus = metav1.ConditionFalse
		progressingStatus = metav1.ConditionFalse
		removingStatus = metav1.ConditionTrue
		availableStatus = metav1.ConditionFalse
	case ovsdpdkoperatorv1alpha1.OvsDpdkBridgeBindingConditionDegraded:
		degradedStatus = metav1.ConditionTrue
		progressingStatus = metav1.ConditionFalse
		removingStatus = metav1.ConditionFalse
		availableStatus = metav1.ConditionFalse
	}

	changed := apimeta.SetStatusCondition(&bb.Status.Conditions,
		metav1.Condition{
			Type:               ovsdpdkoperatorv1alpha1.OvsDpdkBridgeBindingConditionAvailable,
			Status:             availableStatus,
			ObservedGeneration: bb.Generation,
			Reason:             reason,
			Message:            message,
		},
	)
	changed = apimeta.SetStatusCondition(&bb.Status.Conditions,
		metav1.Condition{
			Type:               ovsdpdkoperatorv1alpha1.OvsDpdkBridgeBindingConditionProgressing,
			Status:             progressingStatus,
			ObservedGeneration: bb.Generation,
			Reason:             reason,
			Message:            message,
		},
	) || changed
	changed = apimeta.SetStatusCondition(&bb.Status.Conditions,
		metav1.Condition{
			Type:               ovsdpdkoperatorv1alpha1.OvsDpdkBridgeBindingConditionRemoving,
			Status:             removingStatus,
			ObservedGeneration: bb.Generation,
			Reason:             reason,
			Message:            message,
		},
	) || changed
	changed = apimeta.SetStatusCondition(&bb.Status.Conditions,
		metav1.Condition{
			Type:               ovsdpdkoperatorv1alpha1.OvsDpdkBridgeBindingConditionDegraded,
			Status:             degradedStatus,
			ObservedGeneration: bb.Generation,
			Reason:             reason,
			Message:            message,
		},
	) || changed

	if !changed {
		return nil
	}

	return r.Status().Update(ctx, bb)
}

func resourcePolicyNamespacedName(bb *ovsdpdkoperatorv1alpha1.OvsDpdkBridgeBinding, ns string) k8stypes.NamespacedName {
	return k8stypes.NamespacedName{
		Name:      fmt.Sprintf("ovs-dpdk-policy-%s-%s-", bb.Name, nmstateutil.ShortHashStringMap(bb.Spec.NodeSelector)),
		Namespace: ns,
	}
}

func mapToNodeSelector(labels map[string]string) *corev1.NodeSelector {
	if len(labels) == 0 {
		return nil
	}

	// Sort keys for deterministic output (important for controllers/reconcilers)
	keys := slices.Sorted(maps.Keys(labels))

	requirements := make([]corev1.NodeSelectorRequirement, 0, len(keys))
	for _, k := range keys {
		requirements = append(requirements, corev1.NodeSelectorRequirement{
			Key:      k,
			Operator: corev1.NodeSelectorOpIn,
			Values:   []string{labels[k]},
		})
	}

	return &corev1.NodeSelector{
		NodeSelectorTerms: []corev1.NodeSelectorTerm{
			{
				MatchExpressions: requirements,
			},
		},
	}
}
