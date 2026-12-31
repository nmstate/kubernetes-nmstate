/*
Copyright The Kubernetes NMState Authors.


Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controllers

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/go-logr/logr"
	"github.com/pkg/errors"
	rbac "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/source"

	"github.com/nmstate/kubernetes-nmstate/api/names"
	"github.com/nmstate/kubernetes-nmstate/api/shared"
	nmstatev1 "github.com/nmstate/kubernetes-nmstate/api/v1"
	"github.com/nmstate/kubernetes-nmstate/pkg/environment"
	"github.com/nmstate/kubernetes-nmstate/pkg/render"
	nmstatetls "github.com/nmstate/kubernetes-nmstate/pkg/tls"
)

const (
	nmstateOperatorFieldOwner = client.FieldOwner("nmstate-operator")

	// The periodic resync interval.
	// We will re-run the reconciliation logic, even if the NMState
	// configuration hasn't changed. This ensures that externally
	// modified resources (e.g. namespace annotations) are restored.
	ResyncPeriod          = 5 * time.Minute
	pluginNginxConfigName = "nginx-conf"
)

var obsoleteWebhooks = []string{
	"nodenetworkconfigurationpolicies-update-validate.nmstate.io",
	"nodenetworkconfigurationpolicies-create-validate.nmstate.io",
}

// NMStateReconciler reconciles a NMState object
type NMStateReconciler struct {
	client.Client
	APIClient   client.Client
	Log         logr.Logger
	Scheme      *runtime.Scheme
	IsOpenShift bool
	deployments []client.ObjectKey
	daemonSets  []client.ObjectKey
	// tlsProfileWarning describes cluster TLS profile entries that cannot be
	// honored; reported as a Degraded condition. Request-scoped.
	tlsProfileWarning string
}

// Core resources: services, endpoints, events, configmaps need full CRUD for handler deployment manifests.
// +kubebuilder:rbac:groups="",resources=services;endpoints;events;configmaps,verbs=get;list;watch;create;update;patch;delete
// Pods are created indirectly via Deployments/DaemonSets — operator only needs read access.
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch
// Secrets: operator only deletes one obsolete webhook secret during cleanup; cert-manager (handler SA) handles creation.
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch;delete
// ServiceAccounts: operator creates handler SA.
// +kubebuilder:rbac:groups="",resources=serviceaccounts,verbs=get;list;watch;create;update;patch;delete
// Namespaces: operator creates handler namespace but never deletes it.
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=get;list;watch;create;update;patch
// +kubebuilder:rbac:groups="",resources=nodes,verbs=list;get
// +kubebuilder:rbac:groups=policy,resources=poddisruptionbudgets,verbs=get;list;watch;create;update;patch;delete
// Admission webhooks: operator manages webhook configurations for the handler.
// +kubebuilder:rbac:groups=admissionregistration.k8s.io,resources=mutatingwebhookconfigurations;validatingadmissionpolicies;validatingadmissionpolicybindings,verbs=get;list;watch;create;update;patch;delete
// RBAC: operator creates handler ClusterRoles/Roles and bindings.
// escalate is required because the handler ClusterRole contains permissions the operator itself does not hold.
// bind is required on roles/clusterroles to create bindings referencing those roles.
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=clusterroles;roles,verbs=get;list;watch;create;update;patch;delete;escalate;bind
// +kubebuilder:rbac:groups=rbac.authorization.k8s.io,resources=clusterrolebindings;rolebindings,verbs=get;list;watch;create;update;patch;delete
// nmstate.io: explicit resources instead of wildcard; includes /status subresources.
// +kubebuilder:rbac:groups=nmstate.io,resources=nmstates;nodenetworkstates;nodenetworkconfigurationpolicies;nodenetworkconfigurationenactments,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=nmstate.io,resources=nmstates/finalizers,verbs=update
// +kubebuilder:rbac:groups=nmstate.io,resources=nmstates/status;nodenetworkstates/status;nodenetworkconfigurationpolicies/status;nodenetworkconfigurationenactments/status,verbs=get;update;patch
// CRDs: operator manages the 3 nmstate CRDs — no need for wildcard over all apiextensions resources.
// +kubebuilder:rbac:groups=apiextensions.k8s.io,resources=customresourcedefinitions,verbs=get;list;watch;create;update;patch;delete
// Apps: cluster-scoped for handler DaemonSet and Deployments.
// +kubebuilder:rbac:groups=apps,resources=deployments;daemonsets;replicasets;statefulsets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="console.openshift.io",resources=consoleplugins,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="operator.openshift.io",resources=consoles,verbs=list;get;watch;update
// +kubebuilder:rbac:groups="monitoring.coreos.com",resources=servicemonitors;prometheusrules,verbs=list;get;watch;update;create;patch
// +kubebuilder:rbac:groups="networking.k8s.io",resources=networkpolicies,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="config.openshift.io",resources=apiservers,verbs=get;list;watch

func (r *NMStateReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	_ = r.Log.WithValues("nmstate", req.NamespacedName)
	r.Log.Info("Starting Reconcile")
	instance := &nmstatev1.NMState{}
	err := r.Get(ctx, req.NamespacedName, instance)
	if err != nil {
		if apierrors.IsNotFound(err) {
			// Request object not found, could have been deleted after reconcile req.
			// Owned objects are automatically garbage collected. For additional cleanup logic use finalizers.
			// Return and don't requeue
			return ctrl.Result{}, nil
		}
		// Error reading the object - requeue the req.
		return ctrl.Result{}, err
	}

	// Fetch the NMState instance
	instanceList := &nmstatev1.NMStateList{}
	if err := r.List(ctx, instanceList, &client.ListOptions{}); err != nil {
		err = errors.Wrap(err, "failed listing all NMState instances")
		r.setDegradedCondition(ctx, instance, shared.NmstateInternalError, err.Error())
		return ctrl.Result{}, err
	}

	// We only want one instance of NMState. Ignore anything after that.
	if len(instanceList.Items) > 0 {
		if len(instanceList.Items) > 1 {
			sort.Slice(instanceList.Items, func(i, j int) bool {
				return instanceList.Items[j].CreationTimestamp.After(instanceList.Items[i].CreationTimestamp.Time)
			})
		}
		if instanceList.Items[0].Name != req.Name {
			r.Log.Info("Ignoring NMState.nmstate.io because one already exists and does not match existing name")
			err = r.Delete(ctx, instance, &client.DeleteOptions{})
			if err != nil {
				r.Log.Error(err, "failed to remove NMState.nmstate.io instance")
			}
			return ctrl.Result{}, nil
		}
	}

	r.deployments = []client.ObjectKey{}
	r.daemonSets = []client.ObjectKey{}
	r.tlsProfileWarning = ""

	if err := r.applyManifests(instance, ctx); err != nil {
		r.setDegradedCondition(ctx, instance, shared.NmstateInternalError, err.Error())
		return ctrl.Result{}, err
	}

	if err := r.cleanupObsoleteResources(ctx); err != nil {
		return ctrl.Result{}, err
	}

	if err := r.reconcileStatus(ctx, instance); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed reconciling status: %w", err)
	}

	r.Log.Info("Reconcile complete.")
	return ctrl.Result{RequeueAfter: ResyncPeriod}, nil
}

func (r *NMStateReconciler) SetupWithManager(mgr ctrl.Manager) error {
	controllerBuilder := ctrl.NewControllerManagedBy(mgr).
		For(&nmstatev1.NMState{}, builder.WithPredicates(nmstateWatchPredicate())).
		Owns(&appsv1.Deployment{}).
		Owns(&appsv1.DaemonSet{}).
		// Watch the handler namespace so that externally modified metadata
		// (e.g. annotations) is restored without waiting for the periodic
		// resync. The manager cache is restricted to the handler namespace
		// for Namespace objects, but we filter here too in case that ever
		// changes.
		Watches(&corev1.Namespace{}, handler.EnqueueRequestsFromMapFunc(r.nmstateRequestsFromHandlerNamespace))

	// On OpenShift, watch APIServer CR changes to detect TLS profile updates.
	// This triggers a reconcile that updates the TLS ConfigMap and rolls
	// webhook/metrics Deployments via a hash annotation.
	//
	// OpenShift detection is based on the presence of SCCs (see
	// pkg/cluster.IsOpenShift), which clusters like MicroShift serve without
	// serving any config.openshift.io resources. Registering the watch there
	// would fail the informer's initial list/watch and crash the operator, so
	// verify the kind is actually served first.
	if r.IsOpenShift {
		available, err := apiserverAPIAvailable(r.APIClient.RESTMapper())
		if err != nil {
			return fmt.Errorf("failed determining APIServer API availability: %w", err)
		}
		if available {
			apiServerObj := &unstructured.Unstructured{}
			apiServerObj.SetGroupVersionKind(schema.GroupVersionKind{
				Group:   "config.openshift.io",
				Version: "v1",
				Kind:    "APIServer",
			})
			controllerBuilder = controllerBuilder.WatchesRawSource(source.Kind(
				mgr.GetCache(),
				apiServerObj,
				handler.TypedEnqueueRequestsFromMapFunc(
					func(ctx context.Context, obj *unstructured.Unstructured) []ctrl.Request {
						return []ctrl.Request{{NamespacedName: types.NamespacedName{Name: "nmstate"}}}
					},
				),
			))
		} else {
			r.Log.Info("Skipping APIServer watch: the cluster does not serve config.openshift.io/v1 APIServer")
		}
	}

	return controllerBuilder.Complete(r)
}

// apiserverAPIAvailable reports whether the cluster serves the
// config.openshift.io/v1 APIServer resource. OpenShift detection (see
// pkg/cluster.IsOpenShift) is based on the presence of SCCs, which clusters
// like MicroShift serve without serving any config.openshift.io resources, so
// code that reads or watches APIServer must verify the kind is actually
// available first.
func apiserverAPIAvailable(mapper meta.RESTMapper) (bool, error) {
	apiserverGVR := schema.GroupVersion{Group: "config.openshift.io", Version: "v1"}.WithResource("apiservers")
	if _, err := mapper.ResourcesFor(apiserverGVR); err != nil {
		if meta.IsNoMatchError(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// nmstateRequestsFromHandlerNamespace maps events on the handler namespace to
// reconcile requests for the deployed NMState CRs so that externally modified
// namespace metadata (e.g. annotations) is restored.
func (r *NMStateReconciler) nmstateRequestsFromHandlerNamespace(ctx context.Context, obj client.Object) []ctrl.Request {
	if obj.GetName() != os.Getenv("HANDLER_NAMESPACE") {
		return nil
	}
	nmstateList := &nmstatev1.NMStateList{}
	if err := r.List(ctx, nmstateList); err != nil {
		r.Log.Error(err, "failed listing NMState CRs to enqueue from namespace event")
		return nil
	}
	requests := []ctrl.Request{}
	for i := range nmstateList.Items {
		requests = append(requests, ctrl.Request{NamespacedName: types.NamespacedName{Name: nmstateList.Items[i].Name}})
	}
	return requests
}

// nmstateWatchPredicate keeps status writes from enqueueing another reconcile.
func nmstateWatchPredicate() predicate.Predicate {
	return predicate.Or(
		predicate.GenerationChangedPredicate{},
		predicate.LabelChangedPredicate{},
		predicate.AnnotationChangedPredicate{},
	)
}

func (r *NMStateReconciler) applyManifests(instance *nmstatev1.NMState, ctx context.Context) error {
	if err := r.applyCRDs(ctx, instance); err != nil {
		return errors.Wrap(err, "failed applying CRDs")
	}

	if err := r.applyNamespace(ctx, instance); err != nil {
		return errors.Wrap(err, "failed applying Namespace")
	}

	if err := r.applyRBAC(ctx, instance); err != nil {
		return errors.Wrap(err, "failed applying RBAC")
	}

	if err := r.applyNetworkPolicies(ctx, instance); err != nil {
		return errors.Wrap(err, "failed applying network policies")
	}

	tlsProfile, err := r.resolveTLSProfile(ctx)
	if err != nil {
		return err
	}
	if err := r.applyHandler(ctx, instance, tlsProfile); err != nil {
		return errors.Wrap(err, "failed applying Handler")
	}

	_, errUIPluginPathExists := os.Stat(filepath.Join(names.ManifestDir, "kubernetes-nmstate", "openshift", "ui-plugin"))
	if r.IsOpenShift && errUIPluginPathExists == nil {
		if err := r.applyOpenshiftUIPlugin(ctx, instance, tlsProfile); err != nil {
			return errors.Wrap(err, "failed applying UI Plugin")
		}
		if err := r.patchOpenshiftConsolePlugin(ctx); err != nil {
			return errors.Wrap(err, "failed enabling the plugin in cluster's console")
		}
	}
	return nil
}

func (r *NMStateReconciler) applyCRDs(ctx context.Context, instance *nmstatev1.NMState) error {
	data := render.MakeRenderData()
	return r.renderAndApply(ctx, instance, data, "crds", false)
}

func (r *NMStateReconciler) applyNamespace(ctx context.Context, instance *nmstatev1.NMState) error {
	data := render.MakeRenderData()
	data.Data["HandlerNamespace"] = environment.GetEnvVar("HANDLER_NAMESPACE", "")
	data.Data["HandlerPrefix"] = environment.GetEnvVar("HANDLER_PREFIX", "")
	data.Data["IsOpenShift"] = r.IsOpenShift

	return r.renderAndApply(ctx, instance, data, "namespace", false)
}

func (r *NMStateReconciler) applyNetworkPolicies(ctx context.Context, instance *nmstatev1.NMState) error {
	data := render.MakeRenderData()
	data.Data["HandlerNamespace"] = environment.GetEnvVar("HANDLER_NAMESPACE", "")
	data.Data["OperatorNamespace"] = environment.GetEnvVar("OPERATOR_NAMESPACE", "")
	data.Data["PluginNamespace"] = environment.GetEnvVar("HANDLER_NAMESPACE", "")
	data.Data["MonitoringNamespace"] = environment.GetEnvVar("MONITORING_NAMESPACE", "")
	data.Data["IsOpenShift"] = r.IsOpenShift

	return r.renderAndApply(ctx, instance, data, "netpol", true)
}

func (r *NMStateReconciler) applyRBAC(ctx context.Context, instance *nmstatev1.NMState) error {
	data := render.MakeRenderData()
	data.Data["HandlerNamespace"] = environment.GetEnvVar("HANDLER_NAMESPACE", "")
	data.Data["HandlerImage"] = environment.GetEnvVar("RELATED_IMAGE_HANDLER_IMAGE", "")
	data.Data["HandlerPullPolicy"] = environment.GetEnvVar("HANDLER_IMAGE_PULL_POLICY", "")
	data.Data["HandlerPrefix"] = environment.GetEnvVar("HANDLER_PREFIX", "")

	if err := setClusterReaderExist(ctx, r.Client, data); err != nil {
		return errors.Wrap(err, "failed checking if cluster-reader ClusterRole exists")
	}

	data.Data["IsOpenShift"] = r.IsOpenShift

	return r.renderAndApply(ctx, instance, data, "rbac", true)
}

// nolint: funlen
func (r *NMStateReconciler) applyHandler(ctx context.Context, instance *nmstatev1.NMState, tlsProfile *operandTLSProfile) error {
	data := render.MakeRenderData()
	// Register ToYaml template method
	data.Funcs["toYaml"] = render.ToYaml
	// Prepare defaults
	masterExistsNoScheduleTolerations := []corev1.Toleration{
		{
			Key:      "node-role.kubernetes.io/master",
			Operator: corev1.TolerationOpExists,
			Effect:   corev1.TaintEffectNoSchedule,
		},
		{
			Key:      "node-role.kubernetes.io/control-plane",
			Operator: corev1.TolerationOpExists,
			Effect:   corev1.TaintEffectNoSchedule,
		},
	}
	operatorExistsToleration := corev1.Toleration{
		Key:      "",
		Operator: corev1.TolerationOpExists,
	}
	handlerTolerations := instance.Spec.Tolerations
	if handlerTolerations == nil {
		handlerTolerations = []corev1.Toleration{operatorExistsToleration}
	}
	handlerAffinity := instance.Spec.Affinity
	if handlerAffinity == nil {
		handlerAffinity = &corev1.Affinity{}
	}

	nodeSelector := instance.Spec.NodeSelector
	if nodeSelector == nil {
		nodeSelector = map[string]string{
			corev1.LabelOSStable: "linux",
		}
	}
	infraNodeSelector := instance.Spec.InfraNodeSelector
	if infraNodeSelector == nil {
		infraNodeSelector = map[string]string{
			corev1.LabelOSStable: "linux",
		}
	}

	infraTolerations := instance.Spec.InfraTolerations
	if infraTolerations == nil {
		infraTolerations = masterExistsNoScheduleTolerations
	}

	infraAffinity := instance.Spec.InfraAffinity
	if infraAffinity == nil {
		infraAffinity = &corev1.Affinity{
			NodeAffinity: &corev1.NodeAffinity{
				PreferredDuringSchedulingIgnoredDuringExecution: []corev1.PreferredSchedulingTerm{
					{
						Weight: 10,
						Preference: corev1.NodeSelectorTerm{
							MatchExpressions: []corev1.NodeSelectorRequirement{
								{
									Key:      "node-role.kubernetes.io/control-plane",
									Operator: corev1.NodeSelectorOpExists,
								},
							},
						},
					},
					{
						Weight: 1,
						Preference: corev1.NodeSelectorTerm{
							MatchExpressions: []corev1.NodeSelectorRequirement{
								{
									Key:      "node-role.kubernetes.io/master",
									Operator: corev1.NodeSelectorOpExists,
								},
							},
						},
					},
				},
			},
		}
	}

	webhookReplicaCountMin, webhookReplicaCountDesired, err := r.webhookReplicaCount(ctx, infraNodeSelector, infraTolerations)
	if err != nil {
		return fmt.Errorf("could not get min replica count for webhook: %w", err)
	}

	selfSignConfiguration := instance.Spec.SelfSignConfiguration
	if selfSignConfiguration == nil {
		selfSignConfiguration = &nmstatev1.SelfSignConfiguration{
			CARotateInterval:    "8760h0m0s",
			CAOverlapInterval:   "24h0m0s",
			CertRotateInterval:  "4380h0m0s",
			CertOverlapInterval: "24h0m0s",
		}
	}

	probeConfig := instance.Spec.ProbeConfiguration

	metricsConfig := instance.Spec.MetricsConfiguration
	if metricsConfig.BindAddress == "" {
		metricsConfig = nmstatev1.NMStateMetricsConfiguration{
			BindAddress: ":8089",
		}
	}

	logLevelHandlerCommandArg := ""
	if instance.Spec.LogLevel == shared.LogLevelDebug {
		logLevelHandlerCommandArg = "debug"
	}

	data.Data["HandlerNamespace"] = environment.GetEnvVar("HANDLER_NAMESPACE", "")
	data.Data["HandlerImage"] = environment.GetEnvVar("RELATED_IMAGE_HANDLER_IMAGE", "")
	data.Data["HandlerPullPolicy"] = environment.GetEnvVar("HANDLER_IMAGE_PULL_POLICY", "")
	data.Data["HandlerPrefix"] = environment.GetEnvVar("HANDLER_PREFIX", "")
	data.Data["MonitoringNamespace"] = environment.GetEnvVar("MONITORING_NAMESPACE", "")
	data.Data["InfraNodeSelector"] = infraNodeSelector
	data.Data["InfraTolerations"] = infraTolerations
	data.Data["WebhookAffinity"] = infraAffinity
	data.Data["WebhookReplicas"] = webhookReplicaCountDesired
	data.Data["WebhookMinReplicas"] = webhookReplicaCountMin
	data.Data["HandlerNodeSelector"] = nodeSelector
	data.Data["HandlerTolerations"] = handlerTolerations
	data.Data["HandlerAffinity"] = handlerAffinity
	data.Data["SelfSignConfiguration"] = selfSignConfiguration
	data.Data["ProbeConfiguration"] = probeConfig
	data.Data["MetricsConfiguration"] = metricsConfig
	data.Data["LogLevelHandlerCommandArg"] = logLevelHandlerCommandArg
	data.Data["IsOpenShift"] = r.IsOpenShift
	data.Data["NNCPMaxRetries"] = environment.GetEnvVar("NNCP_MAX_RETRIES", "5")
	data.Data["NNCPMaxBackoffSeconds"] = environment.GetEnvVar("NNCP_MAX_BACKOFF_SECONDS", "30")
	data.Data["NNCPInitialBackoffSeconds"] = environment.GetEnvVar("NNCP_INITIAL_BACKOFF_SECONDS", "1")

	if tlsProfile != nil {
		data.Data["TLSProfileJSON"] = tlsProfile.json
		data.Data["TLSProfileHash"] = tlsProfile.hash
	}

	return r.renderAndApply(ctx, instance, data, "handler", true)
}

// operandTLSProfile is resolved once per reconcile so every TLS-serving operand
// uses the same cluster configuration, even if the APIServer changes mid-reconcile.
type operandTLSProfile struct {
	spec nmstatetls.TLSProfileSpec
	json string
	hash string
}

func (r *NMStateReconciler) resolveTLSProfile(ctx context.Context) (*operandTLSProfile, error) {
	if !r.IsOpenShift {
		return nil, nil
	}
	profile, err := nmstatetls.FetchAPIServerTLSProfile(ctx, r.APIClient)
	if err != nil {
		// Clusters like MicroShift serve OpenShift SCCs but not the
		// config.openshift.io API group, so the APIServer Get fails with a
		// no-match error. Fall back to the runtime TLS defaults instead of
		// failing every reconcile.
		if !meta.IsNoMatchError(err) {
			return nil, fmt.Errorf("failed fetching TLS profile for ConfigMap: %w", err)
		}
		r.Log.V(1).Info("The cluster does not serve config.openshift.io/v1 APIServer, using the runtime TLS defaults", "error", err)
		profile = nmstatetls.TLSProfileSpec{}
	}
	_, unsupported, err := nmstatetls.NewTLSConfigFromProfile(profile)
	if err != nil {
		return nil, fmt.Errorf("cluster TLS profile cannot be honored: %w", err)
	}
	r.tlsProfileWarning = unsupported.Message()
	tlsJSON, err := json.Marshal(profile)
	if err != nil {
		return nil, fmt.Errorf("failed serializing TLS profile: %w", err)
	}
	return &operandTLSProfile{
		spec: profile,
		json: string(tlsJSON),
		hash: fmt.Sprintf("%x", sha256.Sum256(tlsJSON)),
	}, nil
}

func (r *NMStateReconciler) applyOpenshiftUIPlugin(ctx context.Context, instance *nmstatev1.NMState, tlsProfile *operandTLSProfile) error {
	if tlsProfile == nil {
		return fmt.Errorf("console plugin requires an OpenShift TLS profile")
	}
	nginxTLS, unsupported, err := nmstatetls.NewNginxConfigFromProfile(tlsProfile.spec)
	if err != nil {
		return fmt.Errorf("console plugin TLS profile cannot be honored: %w", err)
	}
	if !unsupported.IsEmpty() {
		if r.tlsProfileWarning != "" {
			r.tlsProfileWarning += "; "
		}
		r.tlsProfileWarning += "console plugin: " + unsupported.Message()
	}
	data := render.MakeRenderData()
	data.Funcs["toYaml"] = render.ToYaml
	data.Data["PluginNamespace"] = environment.GetEnvVar("HANDLER_NAMESPACE", "openshift-nmstate")
	data.Data["PluginName"] = environment.GetEnvVar("PLUGIN_NAME", "nmstate-console-plugin")
	data.Data["PluginImage"] = environment.GetEnvVar("PLUGIN_IMAGE", "quay.io/nmstate/nmstate-console-plugin:release-1.0.0")
	data.Data["PluginPort"] = environment.GetEnvVar("PLUGIN_PORT", "9443")
	data.Data["NginxTLS"] = nginxTLS
	// Use the legacy name only while rendering the content to hash. The
	// applied ConfigMap and Deployment reference use the revision name below.
	data.Data["PluginConfigMapName"] = pluginNginxConfigName

	// if not set in the NMState CR, these entries are nil
	data.Data["InfraNodeSelector"] = instance.Spec.InfraNodeSelector
	data.Data["InfraTolerations"] = instance.Spec.InfraTolerations
	data.Data["InfraAffinity"] = instance.Spec.InfraAffinity

	// Hash the rendered configuration, not certificate contents. The pod must
	// load new TLS policy and other nginx configuration after an update, while
	// serving-certificate rotation remains handled by nginx's variable paths.
	configPath := filepath.Join(names.ManifestDir, "kubernetes-nmstate", "openshift", "ui-plugin", "configmap.yaml")
	configMaps, err := render.RenderTemplate(configPath, &data)
	if err != nil {
		return fmt.Errorf("failed rendering console plugin configuration: %w", err)
	}
	var nginxConfig string
	for _, configMap := range configMaps {
		if configMap.GetKind() == "ConfigMap" && configMap.GetName() == pluginNginxConfigName {
			nginxConfig, _, err = unstructured.NestedString(configMap.Object, "data", "nginx.conf")
			if err != nil {
				return fmt.Errorf("failed reading rendered nginx configuration: %w", err)
			}
		}
	}
	if nginxConfig == "" {
		return fmt.Errorf("rendered console plugin configuration has no nginx.conf")
	}
	// nginx.conf is this ConfigMap's only data entry. If more data or
	// binaryData entries are added, include them in the revision digest too.
	configHash := fmt.Sprintf("%x", sha256.Sum256([]byte(nginxConfig)))
	data.Data["TLSProfileHash"] = configHash
	data.Data["PluginConfigMapName"] = pluginNginxConfigName + "-" + configHash
	// Each pod template references immutable content. An interrupted update
	// or rollback cannot change the configuration mounted by an older template.
	// Retain prior revisions for existing pods/ReplicaSets; their NMState owner
	// reference provides garbage collection when the NMState CR is deleted.
	// RenderDir orders configmap.yaml before deployment.yaml. A failed
	// configuration apply therefore cannot publish the new pod-template hash.
	return r.renderAndApply(ctx, instance, data, filepath.Join("openshift", "ui-plugin"), true)
}

func (r *NMStateReconciler) patchOpenshiftConsolePlugin(ctx context.Context) error {
	// Enable console plugin for nmstate-console if not already enabled
	pluginName := environment.GetEnvVar("PLUGIN_NAME", "nmstate-console-plugin")

	consoleObj := &unstructured.Unstructured{}
	consoleObj.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   "operator.openshift.io",
		Version: "v1",
		Kind:    "Console",
	})

	consoleKey := client.ObjectKey{Name: "cluster"}
	if err := r.Get(ctx, consoleKey, consoleObj); err != nil {
		r.Log.Error(err, "Could not get consoles.operator.openshift.io resource")
		return err
	}

	plugins, _, _ := unstructured.NestedStringSlice(consoleObj.Object, "spec", "plugins")
	if !stringInSlice(pluginName, plugins) {
		r.Log.Info("Enabling kubevirt plugin in Console")
		plugins = append(plugins, pluginName)
		if err := unstructured.SetNestedStringSlice(consoleObj.Object, plugins, "spec", "plugins"); err != nil {
			return fmt.Errorf("could not set spec.plugins: %w", err)
		}
		if err := r.Update(ctx, consoleObj); err != nil {
			r.Log.Error(err, fmt.Sprintf("Could not update resource - APIVersion: %s, Kind: %s, Name: %s",
				consoleObj.GetAPIVersion(), consoleObj.GetKind(), consoleObj.GetName()))
			return err
		}
	}
	return nil
}

func (r *NMStateReconciler) cleanupObsoleteResources(ctx context.Context) error {
	// We are no longer using cert-manager at openshift, let's remove it
	if r.IsOpenShift {
		err := r.Delete(ctx, &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: environment.GetEnvVar("HANDLER_NAMESPACE", ""),
				Name:      environment.GetEnvVar("HANDLER_PREFIX", "") + "nmstate-cert-manager",
			},
		})
		if err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("failed deleting obsolete cert-manager deployment at openshift: %w", err)
		}

		// Remove the non openshift secret
		err = r.Delete(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: environment.GetEnvVar("HANDLER_NAMESPACE", ""),
				Name:      environment.GetEnvVar("HANDLER_PREFIX", "") + "nmstate-webhook",
			},
		})
		if err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("failed deleting old webhook secret at openshift: %w", err)
		}
	}
	return r.cleanupObsoleteWebhooks(ctx)
}

// Before applying the single-container metrics template, remove the proxy
// left by pre-SSA operators. Omitting it from an apply can retain the proxy
// (also binding :8443) or leave it without an image, failing validation.
func (r *NMStateReconciler) removeLegacyMetricsProxy(ctx context.Context, owner *nmstatev1.NMState, key client.ObjectKey) error {
	deployment := &appsv1.Deployment{}
	if err := r.APIClient.Get(ctx, key, deployment); err != nil {
		return client.IgnoreNotFound(err)
	}
	if !metav1.IsControlledBy(deployment, owner) {
		return nil
	}
	containers := deployment.Spec.Template.Spec.Containers
	for i := range containers {
		if containers[i].Name == "kube-rbac-proxy" {
			patch := client.StrategicMergeFrom(deployment.DeepCopy(), client.MergeFromWithOptimisticLock{})
			deployment.Spec.Template.Spec.Containers = slices.Delete(containers, i, i+1)
			return r.APIClient.Patch(ctx, deployment, patch)
		}
	}
	return nil
}

// cleanupObsoleteWebhooks removes the validating webhooks that were replaced
// by CRD CEL rules and a ValidatingAdmissionPolicy. Dropping them from the
// manifest is not enough: on clusters where they were created before the
// operator moved to server-side apply they are still owned by the old field
// manager, so applying the manifest does not prune them and, since the webhook
// server does not serve them anymore, every NNCP creation or update is rejected.
func (r *NMStateReconciler) cleanupObsoleteWebhooks(ctx context.Context) error {
	name := "nmstate"
	if prefix := environment.GetEnvVar("HANDLER_PREFIX", ""); prefix != "" {
		name = prefix + "-" + name
	}
	webhookConfiguration := &admissionregistrationv1.MutatingWebhookConfiguration{}
	if err := r.APIClient.Get(ctx, types.NamespacedName{Name: name}, webhookConfiguration); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("failed getting webhook configuration %s: %w", name, err)
	}
	webhooks := slices.DeleteFunc(slices.Clone(webhookConfiguration.Webhooks), func(webhook admissionregistrationv1.MutatingWebhook) bool {
		return slices.Contains(obsoleteWebhooks, webhook.Name)
	})
	if len(webhooks) == len(webhookConfiguration.Webhooks) {
		return nil
	}
	webhookConfiguration.Webhooks = webhooks
	if err := r.APIClient.Update(ctx, webhookConfiguration); err != nil {
		return fmt.Errorf("failed removing obsolete webhooks from webhook configuration %s: %w", name, err)
	}
	r.Log.Info("Removed obsolete webhooks from webhook configuration", "name", name)
	return nil
}

// webhookReplicaCount returns the number of replicas for the nmstate webhook
// deployment based on the underlying infrastructure topology. It returns 2
// values (and error):
// 1. min. number of replicas
// 2. number of desired replicas
// 3. error
//
//nolint:gocritic
func (r *NMStateReconciler) webhookReplicaCount(
	ctx context.Context,
	nodeSelector map[string]string,
	tolerations []corev1.Toleration,
) (int, int, error) {
	const (
		multiNodeClusterReplicaCountDesired = 2
		multiNodeClusterReplicaMinCount     = 1

		singleNodeClusterReplicaCountDesired = 1
		singleNodeClusterReplicaMinCount     = 0
	)

	nodes := corev1.NodeList{}
	err := r.APIClient.List(ctx, &nodes, client.MatchingLabels(nodeSelector))
	if err != nil {
		return 0, 0, fmt.Errorf("failed to get nodes: %w", err)
	}

	infraNodes := 0
	for _, node := range nodes.Items {
		for _, toleration := range tolerations {
			for _, nodeTaint := range node.Spec.Taints {
				if nodeTaint.Key == toleration.Key &&
					nodeTaint.Value == toleration.Value &&
					nodeTaint.Effect == toleration.Effect {
					infraNodes++
				}
			}
		}
	}

	if infraNodes > 1 {
		return multiNodeClusterReplicaMinCount, multiNodeClusterReplicaCountDesired, nil
	} else {
		return singleNodeClusterReplicaMinCount, singleNodeClusterReplicaCountDesired, nil
	}
}

func (r *NMStateReconciler) reconcileStatus(ctx context.Context, instance *nmstatev1.NMState) error {
	progressing := []string{}
	for _, deploymentKey := range r.deployments {
		deployment := &appsv1.Deployment{}
		if err := r.Get(ctx, deploymentKey, deployment); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return errors.Wrap(err, "failed to get deployment")
		}
		if deployment.Status.UnavailableReplicas > 0 {
			progressing = append(progressing, fmt.Sprintf(
				"Deployment %q is not available (awaiting %d nodes)",
				deployment.Name, deployment.Status.UnavailableReplicas))
		} else if deployment.Status.AvailableReplicas == 0 && (deployment.Spec.Replicas == nil || *deployment.Spec.Replicas > 0) {
			progressing = append(progressing, fmt.Sprintf(
				"Deployment %q is not yet scheduled on any nodes", deployment.Name))
		} else if deployment.Status.ObservedGeneration < deployment.Generation {
			progressing = append(progressing, fmt.Sprintf(
				"Deployment %q update is being processed (generation %d, observed generation %d)",
				deployment.Name, deployment.Generation, deployment.Status.ObservedGeneration))
		}
	}
	for _, daemonSetKey := range r.daemonSets {
		daemonSet := &appsv1.DaemonSet{}
		if err := r.Get(ctx, daemonSetKey, daemonSet); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return errors.Wrap(err, "failed to get daemonset")
		}
		if daemonSet.Status.NumberUnavailable > 0 {
			progressing = append(progressing, fmt.Sprintf(
				"DaemonSet %q is not available (awaiting %d nodes)",
				daemonSet.Name, daemonSet.Status.NumberUnavailable))
		} else if daemonSet.Status.NumberAvailable == 0 && daemonSet.Status.DesiredNumberScheduled != 0 {
			progressing = append(progressing, fmt.Sprintf("DaemonSet %q is not yet scheduled on any nodes", daemonSet.Name))
		} else if daemonSet.Status.UpdatedNumberScheduled < daemonSet.Status.DesiredNumberScheduled {
			progressing = append(progressing, fmt.Sprintf("DaemonSet %q update is rolling out (%d out of %d updated)",
				daemonSet.Name, daemonSet.Status.UpdatedNumberScheduled, daemonSet.Status.DesiredNumberScheduled))
		} else if daemonSet.Generation > daemonSet.Status.ObservedGeneration {
			progressing = append(progressing, fmt.Sprintf("DaemonSet %q update is being processed (generation %d, observed generation %d)",
				daemonSet.Name, daemonSet.Generation, daemonSet.Status.ObservedGeneration))
		}
	}

	if len(progressing) > 0 {
		instance.Status.Conditions.Set(
			shared.NmstateConditionProgressing,
			corev1.ConditionTrue,
			shared.NmstateDeploying,
			strings.Join(progressing, "\n"),
		)
		instance.Status.Conditions.Set(
			shared.NmstateConditionAvailable,
			corev1.ConditionFalse,
			shared.NmstateDeploying,
			"Deploying is in progress",
		)
		// Clear any previous degraded condition when progressing
		instance.Status.Conditions.Set(
			shared.NmstateConditionDegraded,
			corev1.ConditionFalse,
			shared.NmstateDeploying,
			"Deploying is in progress",
		)
	} else {
		instance.Status.Conditions.Set(
			shared.NmstateConditionProgressing,
			corev1.ConditionFalse,
			shared.NmstateSuccessfullyDeployed,
			"All components are available and ready",
		)
		instance.Status.Conditions.Set(
			shared.NmstateConditionAvailable,
			corev1.ConditionTrue,
			shared.NmstateSuccessfullyDeployed,
			"All components are available and ready",
		)
		if r.tlsProfileWarning != "" {
			instance.Status.Conditions.Set(
				shared.NmstateConditionDegraded,
				corev1.ConditionTrue,
				shared.NmstateTLSProfileNotFullyHonored,
				r.tlsProfileWarning,
			)
		} else {
			// Clear any previous degraded condition when available
			instance.Status.Conditions.Set(
				shared.NmstateConditionDegraded,
				corev1.ConditionFalse,
				shared.NmstateSuccessfullyDeployed,
				"All components are available and ready",
			)
		}
	}

	// Clear managed fields before applying server-side apply to status subresource
	instance.SetManagedFields(nil)

	//nolint:staticcheck // TODO: migrate to SubResource("status").Apply()
	return r.Client.Status().Patch(ctx, instance, client.Apply, nmstateOperatorFieldOwner, client.ForceOwnership)
}

func (r *NMStateReconciler) setDegradedCondition(
	ctx context.Context,
	instance *nmstatev1.NMState,
	reason shared.ConditionReason,
	message string,
) error {
	instance.Status.Conditions.Set(
		shared.NmstateConditionDegraded,
		corev1.ConditionTrue,
		reason,
		message,
	)
	instance.Status.Conditions.Set(
		shared.NmstateConditionAvailable,
		corev1.ConditionFalse,
		reason,
		message,
	)
	instance.Status.Conditions.Set(
		shared.NmstateConditionProgressing,
		corev1.ConditionFalse,
		reason,
		message,
	)

	// Use SSA with ForceOwnership, consistent with reconcileStatus(), to
	// prevent field manager conflicts that make the NMState CR unrecoverable.
	instance.SetManagedFields(nil)
	//nolint:staticcheck // TODO: migrate to SubResource("status").Apply()
	if err := r.Client.Status().Patch(ctx, instance, client.Apply, nmstateOperatorFieldOwner, client.ForceOwnership); err != nil {
		// Callers invoke this helper while already handling another error
		// and ignore its return value, so log the failure here to keep it
		// visible for troubleshooting.
		r.Log.Error(err, "failed to set degraded condition on NMState CR status", "reason", reason)
		return err
	}
	return nil
}

func (r *NMStateReconciler) renderAndApply(
	ctx context.Context,
	instance *nmstatev1.NMState,
	data render.RenderData,
	sourceDirectory string,
	setControllerReference bool,
) error {
	var err error

	sourceFullDirectory := filepath.Join(names.ManifestDir, "kubernetes-nmstate", sourceDirectory)
	objs, err := render.RenderDir(sourceFullDirectory, &data)
	if err != nil {
		return errors.Wrapf(err, "failed to render kubernetes-nmstate %s", sourceDirectory)
	}

	// If no file found in directory - return error
	if len(objs) == 0 {
		return fmt.Errorf("no manifests rendered from %s", sourceFullDirectory)
	}

	for _, obj := range objs {
		// RenderDir seems to add an extra null entry to the list. It appears to be because of the
		// nested templates. This just makes sure we don't try to apply an empty obj.
		if obj.GetName() == "" {
			continue
		}
		if setControllerReference {
			// Set the controller reference. When the CR is removed, it will remove the CRDs as well
			err = controllerutil.SetControllerReference(instance, obj, r.Scheme)
			if err != nil {
				return errors.Wrap(err, "failed to set owner reference")
			}
			if obj.GetKind() == "Deployment" {
				key := client.ObjectKeyFromObject(obj)
				if obj.GetLabels()["component"] == "kubernetes-nmstate-metrics" {
					if err := r.removeLegacyMetricsProxy(ctx, instance, key); err != nil {
						return fmt.Errorf("removing obsolete metrics proxy from %s: %w", key, err)
					}
				}
				r.deployments = append(r.deployments, key)
			} else if obj.GetKind() == "DaemonSet" {
				r.daemonSets = append(r.daemonSets, client.ObjectKeyFromObject(obj))
			}
		}
		// Use server-side apply
		//nolint:staticcheck // TODO: migrate to client.Client.Apply()
		err := r.Patch(ctx, obj, client.Apply, nmstateOperatorFieldOwner, client.ForceOwnership)
		if err != nil {
			// If the CRD doesn't exist (e.g., ServiceMonitor), log a warning and continue
			if meta.IsNoMatchError(err) {
				r.Log.Info("Skipping resource because CRD is not available", "kind", obj.GetKind(), "name", obj.GetName(), "error", err.Error())
				continue
			}
			return errors.Wrap(err, "failed applying server-side apply on nmstate owned resource")
		}
	}
	return nil
}

func setClusterReaderExist(ctx context.Context, c client.Client, data render.RenderData) error {
	var clusterReader rbac.ClusterRole
	key := types.NamespacedName{Name: "cluster-reader"}
	err := c.Get(ctx, key, &clusterReader)

	found := true
	if err != nil {
		if !apierrors.IsNotFound(err) {
			return err
		}
		found = false
	}

	data.Data["ClusterReaderExists"] = found
	return nil
}

func stringInSlice(a string, list []string) bool {
	return slices.Contains(list, a)
}
