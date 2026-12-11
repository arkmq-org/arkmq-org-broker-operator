/*
Copyright 2026.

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
	"encoding/json"
	"fmt"
	"path"
	"reflect"
	"sort"

	"strings"

	"github.com/arkmq-org/arkmq-org-broker-operator/v2/pkg/monitoring"
	monitoringv1 "github.com/prometheus-operator/prometheus-operator/pkg/apis/monitoring/v1"

	broker "github.com/arkmq-org/arkmq-org-broker-operator/v2/api/v1beta2"
	"github.com/arkmq-org/arkmq-org-broker-operator/v2/pkg/appselector"
	brokerproperties "github.com/arkmq-org/arkmq-org-broker-operator/v2/pkg/brokerproperties"
	servicemetrics "github.com/arkmq-org/arkmq-org-broker-operator/v2/pkg/metrics"
	"github.com/arkmq-org/arkmq-org-broker-operator/v2/pkg/resources"
	"github.com/arkmq-org/arkmq-org-broker-operator/v2/pkg/resources/environments"
	"github.com/arkmq-org/arkmq-org-broker-operator/v2/pkg/resources/networkpolicies"
	"github.com/arkmq-org/arkmq-org-broker-operator/v2/pkg/resources/secrets"
	"github.com/arkmq-org/arkmq-org-broker-operator/v2/pkg/templates"
	mgmt "github.com/arkmq-org/arkmq-org-broker-operator/v2/pkg/utils/artemis"
	"github.com/arkmq-org/arkmq-org-broker-operator/v2/pkg/utils/common"
	jolokia_client "github.com/arkmq-org/arkmq-org-broker-operator/v2/pkg/utils/jolokia_client"
	"github.com/arkmq-org/arkmq-org-broker-operator/v2/pkg/utils/selectors"
	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	builder_opts "sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

type BrokerServiceReconciler struct {
	*ReconcilerLoop
	brokerTLS *brokerproperties.BrokerTLSSpec
}

type BrokerServiceInstanceReconciler struct {
	*BrokerServiceReconciler
	instance          *broker.BrokerService
	status            *broker.BrokerServiceStatus
	drainingAddresses map[string]map[string]bool
}

func (reconciler BrokerServiceInstanceReconciler) InitDeployedByNamedKind() error {
	reconciler.deployed = make(map[reflect.Type][]client.Object)
	key := client.ObjectKeyFromObject(reconciler.instance)
	for _, obj := range reconciler.getOrderedResources() {
		key.Name = obj.GetName()
		t := reflect.TypeOf(obj).Elem()
		if err := reconciler.Get(context.TODO(), key, obj); err != nil {
			if !errors.IsNotFound(err) {
				return err
			}
		} else {
			reconciler.deployed[t] = append(reconciler.deployed[t], obj)
			reconciler.log.V(2).Info("Deployed", "Type", t, "Name", obj.GetName())
		}
	}
	return nil
}

// we need to preserve all of our dependents to remain functional pending empty
func (reconciler BrokerServiceInstanceReconciler) processFinalizers() bool {
	instanceHasFinalizer := controllerutil.ContainsFinalizer(reconciler.instance, broker.AddressesPendingEmptyFinalizer)
	if !instanceHasFinalizer {
		// delete all our desired
		reconciler.desired = nil
	}
	return !instanceHasFinalizer
}

func NewBrokerServiceReconciler(client client.Client, scheme *runtime.Scheme, config *rest.Config, logger logr.Logger) *BrokerServiceReconciler {
	reconciler := BrokerServiceReconciler{
		ReconcilerLoop: &ReconcilerLoop{KubeBits: &KubeBits{client, scheme, config, logger}},
	}
	reconciler.ReconcilerLoopType = &reconciler
	return &reconciler
}

func (r *BrokerServiceReconciler) WithBrokerTLS(tls *brokerproperties.BrokerTLSSpec) *BrokerServiceReconciler {
	r.brokerTLS = tls
	return r
}

//+kubebuilder:rbac:groups=broker.arkmq.org,namespace=arkmq-org-broker-operator,resources=brokerservices,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=broker.arkmq.org,namespace=arkmq-org-broker-operator,resources=brokerservices/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=monitoring.coreos.com,namespace=arkmq-org-broker-operator,resources=servicemonitors,verbs=get;list;watch;create;update;delete
//+kubebuilder:rbac:groups=broker.arkmq.org,namespace=arkmq-org-broker-operator,resources=brokerservices/finalizers,verbs=update
//+kubebuilder:rbac:groups=broker.arkmq.org,namespace=arkmq-org-broker-operator,resources=brokerapps,verbs=get;list;watch;update;patch
//+kubebuilder:rbac:groups=broker.arkmq.org,namespace=arkmq-org-broker-operator,resources=brokerapps/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=broker.arkmq.org,namespace=arkmq-org-broker-operator,resources=brokerapps/finalizers,verbs=update

func (reconciler *BrokerServiceReconciler) Reconcile(ctx context.Context, request ctrl.Request) (ctrl.Result, error) {
	instance := &broker.BrokerService{}
	var err = reconciler.Get(ctx, request.NamespacedName, instance)
	if err != nil {
		if errors.IsNotFound(err) {
			servicemetrics.DeleteServiceMetrics(request.Name, request.Namespace)
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	localLoop := &ReconcilerLoop{
		KubeBits: &KubeBits{
			Client: reconciler.Client,
			Scheme: reconciler.Scheme,
			Config: reconciler.Config,
			log:    reconciler.log.WithValues("CR", request.Namespace+"/"+request.Name),
		},
		ReconcilerLoopType: reconciler,
	}

	processor := BrokerServiceInstanceReconciler{
		BrokerServiceReconciler: &BrokerServiceReconciler{ReconcilerLoop: localLoop, brokerTLS: reconciler.brokerTLS},
		instance:                instance,
		status:                  instance.Status.DeepCopy(),
	}

	processor.log.V(2).Info("Processing...", "CR ver", instance.ResourceVersion, "CR Gen", instance.Generation)

	finalizerRemoved, err := processor.reconcileService(ctx)
	if err == nil && finalizerRemoved {
		if err = reconciler.Update(ctx, instance); err == nil {
			processor.log.V(1).Info("Finalizer removed")
			servicemetrics.DeleteServiceMetrics(instance.Name, instance.Namespace)
		}
	}

	processor.log.V(2).Info("Processed...", "CR ver", instance.ResourceVersion, "CR Gen", instance.Generation, "error", err)

	statusErr, retry := processor.processStatus(err)
	if err != nil {
		// Handle reconcile error based on type
		if _, ok := err.(*ValidationError); ok {
			// Validation error - don't retry (wait for spec change)
			return ctrl.Result{}, nil
		}

		// exponential backoff retry
		return ctrl.Result{}, err
	}
	if statusErr != nil {
		return ctrl.Result{}, fmt.Errorf("failed to update status: error %w", statusErr)
	}
	if retry {
		return ctrl.Result{RequeueAfter: common.GetReconcileResyncPeriod()}, nil
	}

	// Success
	return ctrl.Result{}, nil
}

func (processor *BrokerServiceInstanceReconciler) reconcileService(ctx context.Context) (finalizerRemoved bool, err error) {
	if err = processor.validateSpec(); err != nil {
		return false, err
	}
	if err = processor.InitDeployedByNamedKind(); err != nil {
		return false, err
	}
	if err = processor.processSpec(); err != nil {
		return false, err
	}
	if err = processor.ensurePendingEmptyFinalizer(ctx, processor.instance); err != nil {
		return false, err
	}
	if err = processor.handlePendingEmptyFinalizerRemovalOnDelete(ctx, processor.instance); err != nil {
		return false, err
	}
	finalizerRemoved = processor.processFinalizers()
	if err = processor.SyncDesiredWithDeployed(nil); err != nil {
		return false, err
	}
	return finalizerRemoved, nil
}

// can be deleted once all deployed apps are finalized
func (reconciler *BrokerServiceReconciler) handlePendingEmptyFinalizerRemovalOnDelete(ctx context.Context, instance *broker.BrokerService) (err error) {
	if instance.DeletionTimestamp == nil {
		// not yet deleted
		return nil
	}

	if !controllerutil.ContainsFinalizer(instance, broker.AddressesPendingEmptyFinalizer) {
		// complete
		return nil
	}

	// fetch again to have a fresh view of finalizers
	apps := &broker.BrokerAppList{}
	svcKey := instance.Namespace + ":" + instance.Name
	if err = reconciler.List(ctx, apps, client.MatchingFields{common.AppServiceBindingField: svcKey}); err != nil {
		return err
	}
	for i := range apps.Items {
		if controllerutil.ContainsFinalizer(&apps.Items[i], broker.AddressesPendingEmptyFinalizer) {
			return nil
		}
	}

	// allow deletion to complete at end of reconcile
	controllerutil.RemoveFinalizer(instance, broker.AddressesPendingEmptyFinalizer)
	return nil
}

func (reconciler *BrokerServiceReconciler) ensurePendingEmptyFinalizer(ctx context.Context, brokerService *broker.BrokerService) (err error) {
	if brokerService.DeletionTimestamp == nil && controllerutil.AddFinalizer(brokerService, broker.AddressesPendingEmptyFinalizer) {
		if updateErr := reconciler.Update(ctx, brokerService); updateErr != nil {
			err = fmt.Errorf("failed to add pending-empty finalizer to service %s: %v", brokerService.Name, updateErr)
		}
	}
	return err
}

// instance specifics for a reconciler loop
func (r *BrokerServiceReconciler) getOwned() []client.ObjectList {
	// due to finalizer needing dependents, we cannot use owner references and GC or they will
	// get cascade deleted!
	return []client.ObjectList{}
}

func (r *BrokerServiceReconciler) getOrderedTypeList() []reflect.Type {
	// we want to create/update in this order
	return []reflect.Type{
		reflect.TypeOf(corev1.Secret{}),
		reflect.TypeOf(broker.Broker{}),
		reflect.TypeOf(corev1.Service{}),
		reflect.TypeOf(monitoringv1.ServiceMonitor{})}
}

func (r *BrokerServiceInstanceReconciler) getOrderedResources() []client.Object {
	list := []client.Object{
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: r.appPropertiesSecretName()}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: r.controlPlaneSecretName()}},
		&broker.Broker{ObjectMeta: metav1.ObjectMeta{Name: r.instance.Name}},
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: r.instance.Name}},
	}

	if monitoring.IsPrometheusAvailable(r.RESTMapper()) {
		list = append(list, &monitoringv1.ServiceMonitor{ObjectMeta: metav1.ObjectMeta{Name: monitoring.WiringName(r.instance.Name)}})
	}
	return list
}

func (reconciler *BrokerServiceInstanceReconciler) validateSpec() error {
	// Validate resource name
	if err := ValidateResourceName(reconciler.instance.Name); err != nil {
		return err
	}

	// Validate CEL expression if provided
	if reconciler.instance.Spec.AppSelectorExpression != "" {
		if err := appselector.ValidateExpression(reconciler.instance.Spec.AppSelectorExpression); err != nil {
			return NewValidationError(
				broker.ValidConditionSpecSelectorError,
				"invalid appSelectorExpression: %v", err)
		}
	}

	return nil
}

// processMonitoring generates what a Prometheus needs to scrape this service's
// brokers under the prometheus identity, which the broker grants the broad
// "metrics" role and which therefore sees every app's queues. Each app queue's
// series carry the owning app's namespace, so this one scrape serves every
// tenant, and broker-wide series stay with the service.
//
// Silently generates nothing when the ServiceMonitor kind is not served; the
// BrokerService is perfectly functional without it.
func (reconciler *BrokerServiceInstanceReconciler) processMonitoring() {
	instance := reconciler.instance

	if !monitoring.IsPrometheusAvailable(reconciler.RESTMapper()) {
		reconciler.log.V(1).Info("prometheus-operator is not available, skipping ServiceMonitor generation",
			"service", instance.Name)
		return
	}

	// Without a prometheus certificate there is no identity to scrape as, and the
	// broker would reject the connection. Not an error: the same absence is
	// tolerated when resolving the control plane CNs.
	promCertSecret := common.GetPrometheusCertSecretNameFor(instance.Name, instance.Namespace, reconciler.Client, reconciler.log)
	if _, err := common.GetNamespacedSecretWithLog(reconciler.Client, promCertSecret, instance.Namespace, reconciler.log); err != nil {
		reconciler.log.V(1).Info("no prometheus cert, generating no ServiceMonitor",
			"service", instance.Name, "secret", promCertSecret)
		return
	}

	caRef := monitoring.CARef(reconciler.Client, reconciler.log)
	if caRef == nil {
		reconciler.log.V(1).Info("no ca bundle, generating no ServiceMonitor", "service", instance.Name)
		return
	}

	var existing *monitoringv1.ServiceMonitor
	if obj := reconciler.CloneOfDeployed(reflect.TypeOf(monitoringv1.ServiceMonitor{}), monitoring.WiringName(instance.Name)); obj != nil {
		existing = obj.(*monitoringv1.ServiceMonitor)
	}

	reconciler.TrackDesired(monitoring.BuildServiceMonitor(monitoring.ScrapeTarget{
		Owner:           instance,
		ServiceSelector: map[string]string{selectors.LabelBrokerService: instance.Name},
		// The operand certificate is issued for the service name and for
		// *.<svc>-hdls-svc.<ns>.svc.<domain>. The scrape reaches a pod by IP, and
		// only the wildcard covers a name that is the pod's, so verify against one
		// of those: every pod presents the same certificate.
		ServerName:       common.OrdinalFQDNS(instance.Name, instance.Namespace, 0),
		ClientCertSecret: promCertSecret,
		CA:               caRef,
		Labels:           monitoring.Labels("broker-service", instance.Name, instance.Name),
	}, existing))
}

func (reconciler *BrokerServiceInstanceReconciler) processSpec() (err error) {
	if err = reconciler.processBroker(); err != nil {
		return err
	}

	// Process service
	if err := reconciler.processService(); err != nil {
		return err
	}

	reconciler.processMonitoring()

	return nil
}

func (reconciler *BrokerServiceInstanceReconciler) processBroker() (err error) {

	var desired *broker.Broker
	obj := reconciler.CloneOfDeployed(reflect.TypeOf(broker.Broker{}), reconciler.instance.Name)
	if obj != nil {
		desired = obj.(*broker.Broker)
	} else {
		desired = common.GenerateBroker(reconciler.instance.Name, reconciler.instance.Namespace)
	}
	desired.Spec.PersistenceEnabled = false
	desired.Spec.Labels = map[string]string{
		// App-specific recommended labels (name/instance/part-of are set by the Broker labeler).
		selectors.LabelAppKubernetesComponent: "broker-service",
		selectors.LabelAppKubernetesManagedBy: common.OperatorName,
		// Domain-specific labels
		selectors.LabelBrokerService: reconciler.instance.Name,
	}
	desired.Spec.Env = reconciler.instance.Spec.Env
	if jvmArg := reconciler.brokerTLS.ServerProtocolsJVMArg(); jvmArg != "" {
		desired.Spec.Env = append(desired.Spec.Env, corev1.EnvVar{
			Name:  "JAVA_ARGS_APPEND",
			Value: jvmArg,
		})
	}
	desired.Spec.Resources = reconciler.instance.Spec.Resources

	if reconciler.instance.Spec.Image != nil {
		desired.Spec.Image = *reconciler.instance.Spec.Image
	}

	operandCertSecretName := common.GetOperandCertSecretName(desired, reconciler.Client, reconciler.log)
	caSecretName := common.GetOperatorCASecretName()

	desired.Spec.ExtraMounts.Secrets = []string{
		reconciler.appPropertiesSecretName(),
		reconciler.controlPlaneSecretName(),
		operandCertSecretName,
		caSecretName,
	}

	appPorts, validApps, err := reconciler.processAppSecrets()
	if err != nil {
		return err
	}

	controlPlane, err := reconciler.processControlPlaneSecret(desired, validApps, operandCertSecretName, caSecretName)
	if err != nil {
		return err
	}

	desired.Spec.Env = controlPlaneEnv(reconciler.instance.Spec.Env, controlPlane.systemProps)
	desired.Spec.LivenessProbe = controlPlane.livenessProbe

	desired.Spec.ResourceTemplates = nil
	if common.BrokerNetworkPolicyEnabled() && len(appPorts) > 0 {
		desired.Spec.ResourceTemplates = appendNetworkPolicyTemplate(desired.Spec.ResourceTemplates, appPorts)
	}

	reconciler.TrackDesired(desired)

	return nil
}

func (reconciler *BrokerServiceInstanceReconciler) processAppSecrets() (appPorts []int32, validApps []broker.BrokerApp, err error) {
	// avoid restart for app onboarding with existing mount points
	// TODO potentially N app-secrets to overcome 1Mb size limit
	resourceName := types.NamespacedName{
		Namespace: reconciler.instance.Namespace,
		Name:      reconciler.appPropertiesSecretName(),
	}

	var desired *corev1.Secret

	deployedSecret := reconciler.CloneOfDeployed(reflect.TypeOf(corev1.Secret{}), resourceName.Name)
	if deployedSecret != nil {
		desired = deployedSecret.(*corev1.Secret)
	} else {
		desired = secrets.NewSecret(resourceName, nil, reconciler.dependentLabels())
	}
	reconciler.ensureDependentLabels(desired)

	// find all apps that select this service
	boundApps := &broker.BrokerAppList{}
	bindingKey := reconciler.instance.Namespace + ":" + reconciler.instance.Name
	if err = reconciler.List(context.TODO(), boundApps, client.MatchingFields{common.AppServiceBindingField: bindingKey}); err != nil {
		return nil, nil, err
	}

	// snapshot old data before reset — used to detect removed addresses pending empty
	previousSecretData := desired.Data
	desired.Data = make(map[string][]byte)
	appIdentities := make([]string, 0, len(boundApps.Items))
	validApps = make([]broker.BrokerApp, 0, len(boundApps.Items))
	reconciler.status.PendingEmpty = nil

	type appWithTracker struct {
		app     broker.BrokerApp
		tracker *AddressTracker
	}
	activeAppTrackers := make([]appWithTracker, 0, len(boundApps.Items))

	for _, app := range boundApps.Items {
		if app.Status.BoundSpec == nil {
			continue
		}
		if err = common.ValidateResourceName(app.Name); err != nil {
			reconciler.log.Error(err, "invalid app name", "app", app.Name)
			break
		}
		var tracker *AddressTracker
		tracker, err = reconciler.buildAddressTracker(&app)
		if err != nil {
			reconciler.log.Error(err, "failed to build address tracker for app", "app", app.Name)
			break
		}
		var pendingEmptyComplete bool
		pendingEmptyComplete, err = reconciler.processAddressDrain(&app, tracker, previousSecretData)
		if err != nil {
			reconciler.log.Error(err, "failed to process pending empty for app", "app", app.Name)
			break
		}
		if pendingEmptyComplete {
			continue
		}
		activeAppTrackers = append(activeAppTrackers, appWithTracker{app: app, tracker: tracker})
	}

	// all active apps must be known before filtering cross-app roles
	activeApps := make(map[string]bool, len(activeAppTrackers))
	for i := range activeAppTrackers {
		activeApps[AppIdentity(&activeAppTrackers[i].app)] = true
	}

	if err == nil {
		for i := range activeAppTrackers {
			app := &activeAppTrackers[i].app
			tracker := activeAppTrackers[i].tracker

			reconciler.filterCrossAppRoles(app, tracker, activeApps)

			if err = reconciler.processCapabilities(desired, app, tracker); err != nil {
				reconciler.log.Error(err, "failed to process capabilities for app", "app", app.Name)
				break
			}
			if err = reconciler.processAcceptor(desired, app); err != nil {
				reconciler.log.Error(err, "failed to process acceptor for app", "app", app.Name)
				break
			}
			appIdentities = append(appIdentities, reconciler.provisionedAppIdentity(app))
			validApps = append(validApps, activeAppTrackers[i].app)
			if app.Status.Service != nil && app.Status.Service.AssignedPort != UnassignedPort {
				appPorts = append(appPorts, app.Status.Service.AssignedPort)
			}
		}
	}

	sort.Strings(appIdentities)
	if desired.Annotations == nil {
		desired.Annotations = make(map[string]string)
	}
	desired.Annotations[common.ProvisionedAppsAnnotation] = strings.Join(appIdentities, ",")

	reconciler.TrackDesired(desired)

	return appPorts, validApps, err
}

func (reconciler *BrokerServiceInstanceReconciler) appPropertiesSecretName() string {
	return AppPropertiesSecretName(reconciler.instance.Name)
}

func appendNetworkPolicyTemplate(existing []broker.ResourceTemplate, appPorts []int32) []broker.ResourceTemplate {
	netpolKind := "NetworkPolicy"

	ports := []interface{}{
		map[string]interface{}{"port": int64(networkpolicies.RestrictedJolokiaPort), "protocol": "TCP"},
		map[string]interface{}{"port": int64(networkpolicies.RestrictedPrometheusPort), "protocol": "TCP"},
	}
	for _, p := range appPorts {
		ports = append(ports, map[string]interface{}{"port": int64(p), "protocol": "TCP"})
	}

	patch := map[string]interface{}{
		"spec": map[string]interface{}{
			"ingress": []interface{}{
				map[string]interface{}{"ports": ports},
			},
		},
	}
	patchBytes, _ := json.Marshal(patch)

	// replace any existing NP template rather than appending duplicates
	filtered := make([]broker.ResourceTemplate, 0, len(existing))
	for _, rt := range existing {
		if rt.Selector != nil && rt.Selector.Kind != nil && *rt.Selector.Kind == netpolKind {
			continue
		}
		filtered = append(filtered, rt)
	}

	return append(filtered, broker.ResourceTemplate{
		Selector: &broker.ResourceSelector{Kind: &netpolKind},
		Patch:    runtime.RawExtension{Raw: patchBytes},
	})
}

func AppPropertiesSecretName(name string) string {
	return fmt.Sprintf("%s-app%s", name, common.BrokerPropsSuffix)
}

func PropertiesSecretName(name string) string {
	return fmt.Sprintf("%s%s", name, common.BrokerPropsSuffix)
}

func certSecretName(cr *broker.BrokerService) string {
	return fmt.Sprintf("%s-%s", cr.Name, common.DefaultOperandCertSecretName)
}

func (reconciler *BrokerServiceInstanceReconciler) setValidCondition(err error) {
	condition := metav1.Condition{
		Type:               broker.ValidConditionType,
		Status:             metav1.ConditionTrue,
		Reason:             broker.ValidConditionSuccessReason,
		ObservedGeneration: reconciler.instance.Generation,
	}

	if err != nil {
		condition.Status = metav1.ConditionFalse
		switch typedErr := err.(type) {
		case *ValidationError:
			condition.Reason = typedErr.ConditionReason()
			condition.Message = typedErr.Error()
		case *TransientError:
			condition.Reason = typedErr.ConditionReason()
			condition.Message = typedErr.Error()
		default:
			condition.Reason = broker.ValidConditionResourceErrorReason
			condition.Message = fmt.Sprintf("error on resource crud %v", err)
		}
	}

	meta.SetStatusCondition(&reconciler.status.Conditions, condition)
}

func (reconciler *BrokerServiceInstanceReconciler) resolveAppsProvisioned(deployedBrokerCR *broker.Broker, condition *metav1.Condition) {
	brokerReady := meta.FindStatusCondition(deployedBrokerCR.Status.Conditions, broker.ReadyConditionType)
	if brokerReady == nil || brokerReady.Status != metav1.ConditionTrue {
		condition.Message = fmt.Sprintf("not ready, broker status: %v", deployedBrokerCR.Status)
		return
	}

	appPropsSecretName := AppPropertiesSecretName(reconciler.instance.Name)
	var appliedChecksum string
	for _, ec := range deployedBrokerCR.Status.ExternalConfigs {
		if ec.Name == appPropsSecretName {
			appliedChecksum = ec.DataChecksum
			break
		}
	}
	if appliedChecksum == "" {
		condition.Message = fmt.Sprintf("pending matching externalConfig entry, broker status: %v", deployedBrokerCR.Status)
		return
	}

	secret := &corev1.Secret{}
	secretKey := types.NamespacedName{Name: appPropsSecretName, Namespace: reconciler.instance.Namespace}
	if getErr := reconciler.Get(context.TODO(), secretKey, secret); getErr != nil {
		condition.Message = fmt.Sprintf("failed to get external config secret: %s, reason: %v", secretKey, getErr)
		return
	}

	currentChecksum := brokerproperties.DataChecksum(secret.Data)
	if currentChecksum != appliedChecksum {
		condition.Message = fmt.Sprintf("externalConfig data checksum mismatch, expected: %s, applied: %s, broker status: %v",
			currentChecksum, appliedChecksum, deployedBrokerCR.Status)
		return
	}

	condition.Status = metav1.ConditionTrue
	condition.Reason = broker.AppsProvisionedConditionSyncedReason
	if applied, ok := secret.Annotations[common.ProvisionedAppsAnnotation]; ok && applied != "" {
		reconciler.status.ProvisionedApps = strings.Split(applied, ",")
	} else {
		reconciler.status.ProvisionedApps = nil
	}
}

func (reconciler *BrokerServiceInstanceReconciler) setReadyCondition(generation int64) {
	condition := metav1.Condition{
		Type:               broker.ReadyConditionType,
		Reason:             broker.ReadyConditionReason,
		Status:             metav1.ConditionTrue,
		ObservedGeneration: generation,
	}

	if reconciler.instance.DeletionTimestamp != nil && controllerutil.ContainsFinalizer(reconciler.instance, broker.AddressesPendingEmptyFinalizer) {
		condition.Status = metav1.ConditionFalse
		condition.Reason = broker.ReadyConditionAddressesPendingEmpty
		condition.Message = "Deletion pending, addresses pending empty"
		if len(reconciler.status.PendingEmpty) > 0 {
			pendingApps := make([]string, 0, len(reconciler.status.PendingEmpty))
			for _, ds := range reconciler.status.PendingEmpty {
				pendingApps = append(pendingApps, ds.App)
			}
			condition.Message = fmt.Sprintf("Deletion pending, addresses pending empty for apps: %s", strings.Join(pendingApps, ", "))
		}
	} else {
		ready := meta.IsStatusConditionTrue(reconciler.status.Conditions, broker.DeployedConditionType)
		for _, c := range reconciler.status.Conditions {
			if c.Type != broker.ReadyConditionType && c.Status == metav1.ConditionFalse {
				ready = false
			}
		}
		if !ready {
			condition.Status = metav1.ConditionFalse
			condition.Reason = broker.NotReadyConditionReason
			condition.Message = common.NotReadyConditionMessage
		}
	}

	meta.SetStatusCondition(&reconciler.status.Conditions, condition)
}

func (reconciler *BrokerServiceInstanceReconciler) processStatus(reconcilerError error) (err error, retry bool) {
	// Set Valid condition (always updated)
	reconciler.setValidCondition(reconcilerError)

	generation := reconciler.instance.Generation

	if reconcilerError == nil {
		deployedCondition := metav1.Condition{
			Type:               broker.DeployedConditionType,
			Status:             metav1.ConditionFalse,
			Reason:             broker.DeployedConditionNotReadyReason,
			ObservedGeneration: generation,
		}

		appsProvisionedCondition := metav1.Condition{
			Type:               broker.AppsProvisionedConditionType,
			Status:             metav1.ConditionFalse,
			Reason:             broker.AppsProvisionedConditionWaitingReason,
			ObservedGeneration: generation,
		}

		obj := reconciler.CloneOfDeployed(reflect.TypeOf(broker.Broker{}), reconciler.instance.Name)
		if obj != nil {
			deployed := obj.(*broker.Broker)
			brokerDeployed := meta.FindStatusCondition(deployed.Status.Conditions, broker.DeployedConditionType)
			if brokerDeployed != nil && brokerDeployed.Status == metav1.ConditionTrue {
				deployedCondition.Status = metav1.ConditionTrue
				deployedCondition.Reason = broker.ReadyConditionReason
			} else if brokerDeployed != nil {
				deployedCondition.Message = fmt.Sprintf("awaiting deployed condition, broker status %v", deployed.Status)
			}
			reconciler.resolveAppsProvisioned(deployed, &appsProvisionedCondition)
			reconciler.applyDrainProvisionedTransition(&appsProvisionedCondition)
		} else {
			appsProvisionedCondition.Message = "broker not found"
		}

		meta.SetStatusCondition(&reconciler.status.Conditions, deployedCondition)
		meta.SetStatusCondition(&reconciler.status.Conditions, appsProvisionedCondition)
	}

	reconciler.setReadyCondition(generation)

	reconciler.status.ObservedGeneration = generation

	if !reflect.DeepEqual(reconciler.instance.Status, *reconciler.status) {
		reconciler.instance.Status = *reconciler.status
		err = resources.UpdateStatusWithLog(reconciler.log, reconciler.Client, reconciler.instance)
	}

	servicemetrics.UpdateServiceMetrics(
		reconciler.instance.Name,
		reconciler.instance.Namespace,
		len(reconciler.status.ProvisionedApps),
	)

	if len(reconciler.status.PendingEmpty) > 0 {
		retry = true
	}

	if meta.IsStatusConditionTrue(reconciler.status.Conditions, broker.DeployedConditionType) &&
		!meta.IsStatusConditionTrue(reconciler.status.Conditions, broker.AppsProvisionedConditionType) {
		retry = true
	}

	return err, retry
}

func isAppUnbinding(app *broker.BrokerApp) bool {
	deployedCond := meta.FindStatusCondition(app.Status.Conditions, broker.DeployedConditionType)
	return deployedCond != nil && deployedCond.Reason == broker.DeployedConditionUnbindingReason
}

func (reconciler *BrokerServiceInstanceReconciler) processService() error {

	var desired *corev1.Service

	obj := reconciler.CloneOfDeployed(reflect.TypeOf(corev1.Service{}), reconciler.instance.Name)
	if obj != nil {
		desired = obj.(*corev1.Service)
	} else {
		desired = &corev1.Service{
			TypeMeta: metav1.TypeMeta{
				APIVersion: "v1",
				Kind:       "Service",
			},
			ObjectMeta: metav1.ObjectMeta{
				Name:      reconciler.instance.Name,
				Namespace: reconciler.instance.Namespace,
			},
			Spec: corev1.ServiceSpec{
				ClusterIP: corev1.ClusterIPNone,
			},
		}
	}

	desired.Spec.Selector = map[string]string{
		selectors.LabelBrokerService: reconciler.instance.Name,
	}
	// for the generated ServiceMonitor to find this Service and its metrics port
	desired.Labels = serviceLabels(reconciler.instance)
	desired.Spec.Ports = []corev1.ServicePort{{
		Name:       monitoring.PortName,
		Protocol:   "TCP",
		Port:       monitoring.Port,
		TargetPort: intstr.FromInt32(monitoring.Port),
	}}
	reconciler.TrackDesired(desired)
	return nil
}

// serviceLabels carries the recommended labels its ServiceMonitor does, but not
// app.kubernetes.io/name, which marks what the Broker of the same name manages.
// The ServiceMonitor selects on broker.arkmq.org/service alone: the Broker's own
// Services share the instance label.
func serviceLabels(instance *broker.BrokerService) map[string]string {
	return map[string]string{
		selectors.LabelAppKubernetesInstance:  instance.Name,
		selectors.LabelAppKubernetesComponent: "broker-service",
		selectors.LabelAppKubernetesManagedBy: common.OperatorName,
		selectors.LabelPartOfKey:              selectors.LabelPartOfValue,
		selectors.LabelBrokerService:          instance.Name,
	}
}

// appToServiceHandler handles BrokerApp events and enqueues the affected BrokerService(s).
// On Update, it enqueues both the old and new service if the binding changed.
type appToServiceHandler struct{}

func (h *appToServiceHandler) Create(ctx context.Context, evt event.CreateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	if req := h.getServiceRequest(evt.Object); req != nil {
		q.Add(*req)
	}
}

func (h *appToServiceHandler) Update(ctx context.Context, evt event.UpdateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	oldApp := evt.ObjectOld.(*broker.BrokerApp)
	newApp := evt.ObjectNew.(*broker.BrokerApp)

	oldService := oldApp.Status.Service
	newService := newApp.Status.Service

	// Enqueue old service if binding existed
	if oldService != nil {
		q.Add(reconcile.Request{
			NamespacedName: types.NamespacedName{
				Namespace: oldService.Namespace,
				Name:      oldService.Name,
			},
		})
	}

	// Enqueue new service if binding exists and is different from old
	if newService != nil && !sameService(oldService, newService) {
		q.Add(reconcile.Request{
			NamespacedName: types.NamespacedName{
				Namespace: newService.Namespace,
				Name:      newService.Name,
			},
		})
	}
}

func sameService(a, b *broker.BrokerServiceBindingStatus) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Namespace == b.Namespace && a.Name == b.Name
}

func (h *appToServiceHandler) Delete(ctx context.Context, evt event.DeleteEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	if req := h.getServiceRequest(evt.Object); req != nil {
		q.Add(*req)
	}
}

func (h *appToServiceHandler) Generic(ctx context.Context, evt event.GenericEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	if req := h.getServiceRequest(evt.Object); req != nil {
		q.Add(*req)
	}
}

func (h *appToServiceHandler) getServiceRequest(obj client.Object) *reconcile.Request {
	app := obj.(*broker.BrokerApp)
	if app.Status.Service != nil {
		return &reconcile.Request{
			NamespacedName: types.NamespacedName{
				Namespace: app.Status.Service.Namespace,
				Name:      app.Status.Service.Name,
			},
		}
	}
	return nil
}

func (reconciler *BrokerServiceInstanceReconciler) dependentLabels() map[string]string {
	return map[string]string{
		selectors.LabelBrokerService: reconciler.instance.Name,
	}
}

func (reconciler *BrokerServiceInstanceReconciler) ensureDependentLabels(obj client.Object) {
	labels := obj.GetLabels()
	if labels == nil {
		labels = make(map[string]string)
	}
	labels[selectors.LabelBrokerService] = reconciler.instance.Name
	obj.SetLabels(labels)
}

func dependentToServiceMapper(_ context.Context, obj client.Object) []reconcile.Request {
	svcName, ok := obj.GetLabels()[selectors.LabelBrokerService]
	if !ok || svcName == "" {
		return nil
	}
	return []reconcile.Request{{
		NamespacedName: types.NamespacedName{
			Namespace: obj.GetNamespace(),
			Name:      svcName,
		},
	}}
}

func brokerServiceLabelPredicate() predicate.Predicate {
	sel, err := predicate.LabelSelectorPredicate(metav1.LabelSelector{
		MatchExpressions: []metav1.LabelSelectorRequirement{{
			Key:      selectors.LabelBrokerService,
			Operator: metav1.LabelSelectorOpExists,
		}},
	})
	if err != nil {
		panic(fmt.Sprintf("invalid broker-service label selector: %v", err))
	}
	return sel
}

func (r *BrokerServiceReconciler) SetupWithManager(mgr ctrl.Manager) error {
	// Note: Namespace informer is set up in main.go for CEL evaluation

	// Index BrokerApp by status.service for efficient lookup
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &broker.BrokerApp{}, common.AppServiceBindingField, func(rawObj client.Object) []string {
		app := rawObj.(*broker.BrokerApp)
		if app.Status.Service != nil {
			return []string{app.Status.Service.Key()}
		}
		return nil
	}); err != nil {
		return err
	}

	labelPred := brokerServiceLabelPredicate()

	builder := ctrl.NewControllerManagedBy(mgr).
		For(&broker.BrokerService{}).
		Watches(&broker.BrokerApp{}, &appToServiceHandler{}).
		Watches(&broker.Broker{}, handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []reconcile.Request {
			return []reconcile.Request{{NamespacedName: client.ObjectKeyFromObject(obj)}}
		})).
		Watches(&corev1.Secret{},
			handler.EnqueueRequestsFromMapFunc(dependentToServiceMapper),
			builder_opts.WithPredicates(labelPred)).
		Watches(&corev1.Service{},
			handler.EnqueueRequestsFromMapFunc(dependentToServiceMapper),
			builder_opts.WithPredicates(labelPred))

	return builder.Complete(r)
}

type AddressConfig struct {
	senderRoles     map[string]string
	consumerRoles   map[string]string
	subscriberRoles map[string]string

	// isOwned indicates this app should generate addressConfigurations for this address.
	// True when appNamespace/appName are empty (local reference).
	// False when appNamespace/appName are set (cross-app reference - owner generates config).
	isOwned bool

	isMulticast bool
	isDraining  bool
}

type AddressTracker struct {
	names map[string]*AddressConfig
}

func newAddressTracker() *AddressTracker {
	return &AddressTracker{names: map[string]*AddressConfig{}}
}

func (t *AddressTracker) newAddressConfig() *AddressConfig {
	return &AddressConfig{senderRoles: map[string]string{}, consumerRoles: map[string]string{},
		subscriberRoles: map[string]string{}, isOwned: false, isMulticast: false}
}

func (t *AddressTracker) track(address *broker.AddressRef) *AddressConfig {
	entry, present := t.names[address.Address]
	if !present {
		entry = t.newAddressConfig()
		t.names[address.Address] = entry
	}

	if address.AppName == "" {
		entry.isOwned = true
	}

	return entry
}

func (t *AddressTracker) trackAddressType(addr *broker.AddressType) {
	localAddr := &broker.AddressRef{
		Address: addr.Address,
	}
	addressConfig := t.track(localAddr)
	if isMulticastAddress(addr.PubSub, addr.Subscriptions) {
		addressConfig.isMulticast = true
		for _, subName := range addr.Subscriptions {
			fqqnEntry := t.track(&broker.AddressRef{Address: addr.Address + FQQNSeparator + subName})
			fqqnEntry.isMulticast = true
		}
	}
}

// buildAddressTracker creates an AddressTracker populated from the app's
// deployed spec. For deleting or departing apps the tracker is left empty so
// that detectDrainingAddresses treats all previously-deployed addresses as
// removed. Apps that have never been successfully validated are skipped.
func (reconciler *BrokerServiceInstanceReconciler) buildAddressTracker(app *broker.BrokerApp) (*AddressTracker, error) {
	addressTracker := newAddressTracker()

	role := AppIdentity(app)

	if app.DeletionTimestamp != nil || isAppUnbinding(app) {
		return addressTracker, nil
	}

	spec := &app.Status.BoundSpec.Spec

	for _, addr := range spec.Addresses {
		addressTracker.trackAddressType(&addr)
	}

	for _, capability := range spec.Capabilities {

		var entry *AddressConfig

		for _, addressRef := range capability.ProducerOf {
			entry = addressTracker.track(&addressRef)
			entry.senderRoles[role] = role

			if isMulticastAddress(addressRef.PubSub, addressRef.Subscriptions) {
				entry.isMulticast = true
			}
		}

		for _, addressRef := range capability.ConsumerOf {
			entry = addressTracker.track(&addressRef)

			refIsMulticast := isMulticastAddress(addressRef.PubSub, addressRef.Subscriptions)
			if !refIsMulticast && !hasExplicitRoutingSignal(&addressRef) && entry.isOwned {
				refIsMulticast = entry.isMulticast
			}
			if !refIsMulticast {
				entry.consumerRoles[role] = role

				if entry.isOwned && entry.isMulticast {
					return nil, fmt.Errorf(
						"address '%s' is referenced with both pubSub and non pubSub semantics. "+
							"This creates a conflict. Use consistent semantics for the same address",
						addressRef.Address)
				}
			} else {
				if entry.isOwned && len(entry.consumerRoles) > 0 && !entry.isMulticast {
					return nil, fmt.Errorf(
						"address '%s' is referenced with both pubSub and non pubSub semantics. "+
							"This creates a conflict. Use consistent semantics for the same address",
						addressRef.Address)
				}

				entry.isMulticast = true

				for _, queueName := range addressRef.Subscriptions {
					fqqn := addressRef.Address + FQQNSeparator + queueName
					queueEntry := addressTracker.track(&broker.AddressRef{
						Address:      fqqn,
						AppName:      addressRef.AppName,
						AppNamespace: addressRef.AppNamespace,
					})
					queueEntry.subscriberRoles[role] = role
					queueEntry.isMulticast = true
				}
			}
		}
	}

	return addressTracker, nil
}

// processAddressDrain manages drain for a single app's removed addresses and subscriptions.
// It detects what changed, mutates the tracker to keep draining entries visible to
// processCapabilities, and populates drainingAddresses so filterCrossAppRoles can
// revoke cross-app send permissions for address-level drains.
// Returns complete=true when nothing remains to drain and the caller should skip
// config generation for this app.
func (reconciler *BrokerServiceInstanceReconciler) processAddressDrain(app *broker.BrokerApp, tracker *AddressTracker, oldSecretData map[string][]byte) (complete bool, err error) {
	if app.DeletionTimestamp == nil && hasBoundOwnedContent(app) && controllerutil.AddFinalizer(app, broker.AddressesPendingEmptyFinalizer) {
		if updateErr := reconciler.Update(context.TODO(), app); updateErr != nil {
			return false, fmt.Errorf("failed to add pending-empty finalizer to app %s: %v", app.Name, updateErr)
		}
		reconciler.log.V(2).Info("Added finaliser", "app", client.ObjectKeyFromObject(app))
	}

	if oldSecretData == nil && reconciler.wasAppEverProvisioned(app) {
		reconciler.log.Info("secret missing for provisioned app, deferring drain detection", "app", app.Name)
		return false, nil
	}

	pendingAddresses, err := reconciler.detectDrainingAddresses(app, tracker, oldSecretData)
	if err != nil {
		return false, err
	}
	if len(pendingAddresses) > 0 {
		if reconciler.isDrainConfigApplied(pendingAddresses) {
			pendingAddresses = reconciler.removeFullyDrained(app, pendingAddresses)
		}
	}
	if len(pendingAddresses) > 0 {
		role := AppIdentity(app)
		reconciler.applyDrainingAddresses(role, pendingAddresses, tracker)
		reconciler.status.PendingEmpty = append(reconciler.status.PendingEmpty,
			buildPendingEmptyStatus(role, pendingAddresses))
		reconciler.log.V(2).Info("Pending empty", "Status", reconciler.status.PendingEmpty)
		return false, nil
	}

	if app.DeletionTimestamp != nil {
		return true, reconciler.removePendingEmptyFinalizer(app)
	}
	if isAppUnbinding(app) || !hasBoundOwnedContent(app) {
		return false, reconciler.removePendingEmptyFinalizer(app)
	}
	return false, nil
}

// applyDrainingAddresses adds draining addresses back into the tracker so
// processCapabilities keeps them in the generated config, and populates
// reconciler.drainingAddresses so filterCrossAppRoles can revoke cross-app
// permissions.
func (reconciler *BrokerServiceInstanceReconciler) applyDrainingAddresses(role string, pending []DrainingAddressInfo, tracker *AddressTracker) {
	for _, da := range pending {
		addrType := broker.AddressType{
			Address:       da.Address,
			Subscriptions: da.Subscriptions,
		}
		tracker.trackAddressType(&addrType)
		if len(da.Subscriptions) == 0 && da.WasConsumer {
			entry := tracker.names[da.Address]
			entry.consumerRoles[role] = role
		}
		for _, subName := range da.Subscriptions {
			fqqn := da.Address + FQQNSeparator + subName
			if qe, exists := tracker.names[fqqn]; exists {
				qe.subscriberRoles[role] = role
				qe.isDraining = true
			}
		}
	}
	if reconciler.drainingAddresses == nil {
		reconciler.drainingAddresses = make(map[string]map[string]bool)
	}
	if reconciler.drainingAddresses[role] == nil {
		reconciler.drainingAddresses[role] = make(map[string]bool)
	}
	for _, da := range pending {
		if len(da.Subscriptions) > 0 {
			for _, subName := range da.Subscriptions {
				reconciler.drainingAddresses[role][da.Address+FQQNSeparator+subName] = true
			}
		} else {
			reconciler.drainingAddresses[role][da.Address] = true
		}
	}
}

func buildPendingEmptyStatus(role string, pending []DrainingAddressInfo) broker.PendingEmptyAddressStatus {
	status := broker.PendingEmptyAddressStatus{
		App:      role,
		Messages: make(map[string]string),
	}
	for _, da := range pending {
		for fqqn, count := range da.MessageCounts {
			if count < 0 {
				status.Messages[fqqn] = UnknownCountValue
			} else {
				status.Messages[fqqn] = fmt.Sprintf("%d", count)
			}
		}
	}
	return status
}

func (reconciler *BrokerServiceInstanceReconciler) removePendingEmptyFinalizer(app *broker.BrokerApp) error {
	if controllerutil.RemoveFinalizer(app, broker.AddressesPendingEmptyFinalizer) {
		if updateErr := reconciler.Update(context.TODO(), app); updateErr != nil {
			return fmt.Errorf("failed to remove pending-empty finalizer from app %s: %v", app.Name, updateErr)
		}
	}
	return nil
}

func (reconciler *BrokerServiceInstanceReconciler) filterCrossAppRoles(app *broker.BrokerApp, tracker *AddressTracker, activeApps map[string]bool) {
	role := AppIdentity(app)
	spec := &app.Status.BoundSpec.Spec

	for _, capability := range spec.Capabilities {
		reconciler.filterCrossAppProducers(role, app.Namespace, capability.ProducerOf, tracker, activeApps)
		filterCrossAppConsumers(role, app.Namespace, capability.ConsumerOf, tracker, activeApps)
	}

	for name, entry := range tracker.names {
		if !entry.isOwned && len(entry.senderRoles) == 0 && len(entry.consumerRoles) == 0 && len(entry.subscriberRoles) == 0 {
			delete(tracker.names, name)
		}
	}
}

func (reconciler *BrokerServiceInstanceReconciler) filterCrossAppProducers(role, appNamespace string, refs []broker.AddressRef, tracker *AddressTracker, activeApps map[string]bool) {
	for i := range refs {
		addressRef := &refs[i]
		if addressRef.AppName == "" {
			continue
		}
		entry, exists := tracker.names[addressRef.Address]
		if !exists || entry.isOwned {
			continue
		}
		ownerIdentity := resolveOwnerIdentity(addressRef, appNamespace)
		if !activeApps[ownerIdentity] {
			delete(entry.senderRoles, role)
		} else if addrs, ok := reconciler.drainingAddresses[ownerIdentity]; ok && addrs[addressRef.Address] {
			delete(entry.senderRoles, role)
		}
	}
}

// filterCrossAppConsumers revokes consumer and subscriber roles when the owner
// app is no longer active. Consumers keep their roles when the owner is
// draining — they need to stay active to drain the remaining messages.
func filterCrossAppConsumers(role, appNamespace string, refs []broker.AddressRef, tracker *AddressTracker, activeApps map[string]bool) {
	for i := range refs {
		addressRef := &refs[i]
		if addressRef.AppName == "" {
			continue
		}
		entry, exists := tracker.names[addressRef.Address]
		if !exists || entry.isOwned {
			continue
		}
		ownerIdentity := resolveOwnerIdentity(addressRef, appNamespace)
		if !activeApps[ownerIdentity] {
			delete(entry.consumerRoles, role)
			for _, subName := range addressRef.Subscriptions {
				fqqn := addressRef.Address + FQQNSeparator + subName
				if fqqnEntry, fqqnExists := tracker.names[fqqn]; fqqnExists {
					delete(fqqnEntry.subscriberRoles, role)
				}
			}
		}
	}
}

func resolveOwnerIdentity(addressRef *broker.AddressRef, appNamespace string) string {
	ownerNs := addressRef.AppNamespace
	if ownerNs == "" {
		ownerNs = appNamespace
	}
	return SlashPrefixValue(ownerNs, addressRef.AppName)
}

func (reconciler *BrokerServiceInstanceReconciler) processCapabilities(secret *corev1.Secret, app *broker.BrokerApp, addressTracker *AddressTracker) (err error) {
	cfg := &brokerproperties.CapabilitiesJSON{
		AddressConfigurations: map[string]*brokerproperties.AddressConfiguration{},
		SecurityRoles:         map[string]map[string]*brokerproperties.RolePermissions{},
	}

	metricsRoles := []string{"metrics", metricsRole(AppIdentity(app))}
	grantQueueMetrics := func(queueName string) {
		for _, rbacRole := range metricsRoles {
			cfg.EnsureSecurityRole("mops.queue."+queueName, rbacRole).View = true
			cfg.EnsureSecurityRole("mops.queue."+queueName+".getMessageCount", rbacRole).View = true
			cfg.EnsureSecurityRole("mops.queue."+queueName+".getConsumerCount", rbacRole).View = true
			cfg.EnsureSecurityRole("mops.queue."+queueName+".getDeliveringCount", rbacRole).View = true
			cfg.EnsureSecurityRole("mops.queue."+queueName+".getPersistentSize", rbacRole).View = true
		}
	}

	hasQueues := false
	for addressName, addr := range addressTracker.names {
		var addressKey, queueKey string
		fqqn := strings.SplitN(addressName, FQQNSeparator, 2)
		isFQQN := len(fqqn) > 1
		if isFQQN {
			addressKey = fqqn[0]
			queueKey = fqqn[1]
		} else {
			addressKey = addressName
			queueKey = addressName
		}

		addrCfg := cfg.EnsureAddressConfig(addressKey)

		if addr.isOwned {
			if addr.isMulticast {
				addrCfg.RoutingTypes = brokerproperties.RoutingTypeMulticast
			} else {
				addrCfg.RoutingTypes = brokerproperties.RoutingTypeAnycast
			}
		}

		if !addr.isMulticast {
			qc := addrCfg.EnsureQueueConfig(queueKey)
			qc.RoutingType = brokerproperties.RoutingTypeAnycast
			qc.Address = addressKey
			enabled := true
			qc.Enabled = &enabled
			grantQueueMetrics(queueKey)
			hasQueues = true
		}

		if isFQQN {
			qc := addrCfg.EnsureQueueConfig(queueKey)
			qc.RoutingType = brokerproperties.RoutingTypeMulticast
			qc.Address = addressKey
			enabled := !addr.isDraining
			qc.Enabled = &enabled
			grantQueueMetrics(queueKey)
			hasQueues = true
		}

		for _, role := range addr.senderRoles {
			cfg.EnsureSecurityRole(addressName, producerRole(role)).Send = true
		}
		for _, role := range addr.consumerRoles {
			cfg.EnsureSecurityRole(addressName, consumerRole(role)).Consume = true
		}

		// 2026-05-12T17:17:22.906184695Z Thread-0 (activemq-brokerservice-mqtt119a) INFO AMQ601264: User test-mqtt-app(test-mqtt-app-consumer,test-mqtt-app-producer)@10.244.12.28:45426 gets security check failure, reason = AMQ229213:
		// User: test-mqtt-app does not have permission='CONSUME' for queue my-client.mytopic.* on address mytopic.*
		// securityRoles."(mytopic.*\:\:my-client.mytopic.*)"."test-mqtt-app-consumer".consume=true

		for _, role := range addr.subscriberRoles {
			// but security store does not support literal match markers!
			// https://issues.apache.org/jira/browse/ARTEMIS-6057
			cfg.EnsureSecurityRole(addressName, consumerRole(role)).Consume = true
		}
	}

	if hasQueues {
		cfg.EnsureSecurityRole("mops.mbeanserver.queryMBeans", metricsRole(AppIdentity(app))).View = true
	}

	data, err := json.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("capabilities JSON for %s: %w", AppIdentity(app), err)
	}
	if secret.Data == nil {
		secret.Data = make(map[string][]byte)
	}
	secret.Data[AppIdentityPrefixed(app, "capabilities.json")] = data

	return nil
}

func (reconciler *BrokerServiceInstanceReconciler) processAcceptor(serverConfigPropertiesSecret *corev1.Secret, app *broker.BrokerApp) (err error) {

	// TODO: need data plane trust store, this is access to the control plane trust store
	// they could be the same but we need two accessors
	trustStorePath, err := reconciler.getTrustStorePath(reconciler.instance)
	if err != nil {
		return err
	}

	namespacedName := AppIdentity(app)

	pemCfgkey := UnderscoreAppIdentityPrefixed(app, "tls.pemcfg")
	if serverConfigPropertiesSecret.Data[pemCfgkey], err = reconciler.makePemCfgProps(reconciler.instance); err != nil {
		return err
	}

	realmName := jaasConfigRealmName(app)

	// process authN cert login module params

	/* TODO: pull down full DN from app cert
	// see: appIdentityEntries

	var appCert *tls.Certificate
	if appCert, err = common.ExtractCertFromSecret(...); err != nil {
		return nil, err
	}

	var appCertSubject *pkix.Name
	if operatorCertSubject, err = common.ExtractCertSubject(appCert); err != nil {
		return nil, err
	}
	*/
	usersBuf := brokerproperties.NewPropsWithHeader()
	// Escape app name for safe use in regex pattern to prevent regex injection
	// The namespacedName format is namespace-name which is already validated
	escapedAppName := common.EscapeForRegex(app.Name)
	fmt.Fprintf(usersBuf, "%s=/.*%s.*/\n", namespacedName, escapedAppName)

	certUsersCfgKey := UnderscoreAppIdentityPrefixed(app, common.GetCertUsersKey(realmName))
	serverConfigPropertiesSecret.Data[certUsersCfgKey] = usersBuf.Bytes()

	dedupMap := map[string]string{}
	spec := &app.Status.BoundSpec.Spec
	for _, capability := range spec.Capabilities {
		if len(capability.ConsumerOf) > 0 {
			dedupMap[fmt.Sprintf("%s=%s\n", consumerRole(namespacedName), namespacedName)] = ""
		}
		if len(capability.ProducerOf) > 0 {
			dedupMap[fmt.Sprintf("%s=%s\n", producerRole(namespacedName), namespacedName)] = ""
		}
	}
	if len(reconciler.drainingAddresses[AppIdentity(app)]) > 0 {
		dedupMap[fmt.Sprintf("%s=%s\n", consumerRole(namespacedName), namespacedName)] = ""
	}

	rolesBuf := brokerproperties.NewPropsWithHeader()
	for _, k := range brokerproperties.SortedKeys(dedupMap) {
		fmt.Fprint(rolesBuf, k)
	}

	certRolesCfgKey := UnderscoreAppIdentityPrefixed(app, common.GetCertRolesKey(realmName))
	serverConfigPropertiesSecret.Data[certRolesCfgKey] = rolesBuf.Bytes()

	if app.Status.Service == nil {
		return fmt.Errorf("app %s has no service binding", AppIdentity(app))
	}
	port := app.Status.Service.AssignedPort
	if port == UnassignedPort {
		return fmt.Errorf("app %s has no assigned port", AppIdentity(app))
	}

	name := fmt.Sprintf("%d", port)
	secretsBase := path.Join(common.SecretPathBase, AppPropertiesSecretName(reconciler.instance.Name))

	var enabledCiphers, enabledProtocols string
	if reconciler.brokerTLS != nil {
		enabledCiphers = reconciler.brokerTLS.Ciphers
		enabledProtocols = reconciler.brokerTLS.Protocols
	}

	acceptorJSON := &brokerproperties.AcceptorJSON{
		AcceptorConfigurations: map[string]*brokerproperties.AcceptorConfiguration{
			name: {
				FactoryClassName: brokerproperties.NettyAcceptorFactory,
				Params: brokerproperties.AcceptorParams{
					SecurityDomain:      realmName,
					Host:                "${HOSTNAME}",
					Port:                port,
					SslEnabled:          true,
					NeedClientAuth:      true,
					SaslMechanisms:      brokerproperties.SaslExternal,
					KeyStoreType:        brokerproperties.KeyStoreTypePEMCFG,
					KeyStorePath:        path.Join(secretsBase, pemCfgkey),
					TrustStoreType:      brokerproperties.TrustStoreTypePEMCA,
					TrustStorePath:      trustStorePath,
					EnabledCipherSuites: enabledCiphers,
					EnabledProtocols:    enabledProtocols,
				},
			},
		},
		JaasConfigs: map[string]*brokerproperties.JaasRealmConfig{
			realmName: {
				Modules: brokerproperties.JaasModules{
					Cert: brokerproperties.JaasLoginModule{
						LoginModuleClass: brokerproperties.TextFileCertLoginModule,
						ControlFlag:      brokerproperties.ControlFlagRequired,
						Params: brokerproperties.JaasModuleParams{
							TextFileDNRole: certRolesCfgKey,
							TextFileDNUser: certUsersCfgKey,
							BaseDir:        secretsBase,
							Reload:         true,
						},
					},
				},
			},
		},
	}

	acceptorData, err := json.Marshal(acceptorJSON)
	if err != nil {
		return fmt.Errorf("acceptor JSON for %s: %w", AppIdentity(app), err)
	}
	serverConfigPropertiesSecret.Data[AppIdentityPrefixed(app, "acceptor.json")] = acceptorData

	return nil
}

func (reconciler *BrokerServiceInstanceReconciler) getTrustStorePath(_ *broker.BrokerService) (string, error) {

	var caCertSecret *corev1.Secret
	var caSecretKey string
	var err error
	if caCertSecret, err = common.GetOperatorCASecret(reconciler.Client, reconciler.log); err == nil {
		if caSecretKey, err = common.GetOperatorCASecretKey(reconciler.Client, caCertSecret, reconciler.log); err == nil {
			return fmt.Sprintf("/amq/extra/secrets/%s/%s", caCertSecret.Name, caSecretKey), nil
		}
	}
	return "", NewTransientErrorWithCause(broker.DeployedConditionMissingCertReason,
		fmt.Sprintf("operator CA secret %q not available", common.GetOperatorCASecretName()), err)
}

func (reconciler *BrokerServiceInstanceReconciler) makePemCfgProps(service *broker.BrokerService) ([]byte, error) {
	certSecret := certSecretName(service)
	return templates.Render(templates.PemCfg, templates.PemCfgConfig{
		CertKeyPath: path.Join(common.SecretPathBase, certSecret, "tls.key"),
		CertCrtPath: path.Join(common.SecretPathBase, certSecret, "tls.crt"),
	})
}

func jaasConfigRealmName(app *broker.BrokerApp) string {
	port := int32(DefaultStartPort)
	if app.Status.Service != nil && app.Status.Service.AssignedPort != UnassignedPort {
		port = app.Status.Service.AssignedPort
	}
	return fmt.Sprintf("port-%d", port)
}

func producerRole(prefix string) string {
	return fmt.Sprintf("%s-producer", prefix)
}

func consumerRole(prefix string) string {
	return fmt.Sprintf("%s-consumer", prefix)
}

func metricsRole(prefix string) string {
	return fmt.Sprintf("%s-metrics", prefix)
}

func AppIdentity(app *broker.BrokerApp) string {
	return NameSpacedValue(app, app.Name)
}

func AppIdentityPrefix(app *broker.BrokerApp) string {
	return AppIdentity(app) + "@"
}

func AppIdentityWithGeneration(app *broker.BrokerApp) string {
	return fmt.Sprintf("%s%d", AppIdentityPrefix(app), app.Generation)
}

// AppIdentityWithBoundGeneration returns the identity string using the
// generation of the bound spec. Falls back to the CR generation when no
// bound generation has been recorded yet.
func AppIdentityWithBoundGeneration(app *broker.BrokerApp) string {
	if app.Status.BoundSpec != nil && app.Status.BoundSpec.Generation > 0 {
		return fmt.Sprintf("%s%d", AppIdentityPrefix(app), app.Status.BoundSpec.Generation)
	}
	return AppIdentityWithGeneration(app)
}

// provisionedAppIdentity returns the identity string to use in the secret
// annotation. During drain, it holds the generation at the previously
// provisioned value so that ProvisionedApps only advances once all pending
// addresses are fully drained.
func (reconciler *BrokerServiceInstanceReconciler) provisionedAppIdentity(app *broker.BrokerApp) string {
	if reconciler.drainingAddresses != nil {
		role := AppIdentity(app)
		if _, hasPending := reconciler.drainingAddresses[role]; hasPending {
			prefix := AppIdentityPrefix(app)
			for _, pa := range reconciler.instance.Status.ProvisionedApps {
				if strings.HasPrefix(pa, prefix) {
					return pa
				}
			}
		}
	}
	return AppIdentityWithBoundGeneration(app)
}

func FileAppIdentity(app *broker.BrokerApp) string {
	return DashPrefixValue(app.Namespace, app.Name)
}

func AppIdentityPrefixed(app *broker.BrokerApp, v string) string {
	return DashPrefixValue(FileAppIdentity(app), v)
}

func UnderscoreAppIdentityPrefixed(app *broker.BrokerApp, v string) string {
	return fmt.Sprintf("_%s", AppIdentityPrefixed(app, v))
}

func NameSpacedValue(app *broker.BrokerApp, v string) string {
	return SlashPrefixValue(app.Namespace, v)
}

func DashPrefixValue(prefix, value string) string {
	return fmt.Sprintf("%s-%s", prefix, value)
}

func SlashPrefixValue(prefix, value string) string {
	return fmt.Sprintf("%s/%s", prefix, value)
}

const podNameEnvVarName = "POD_NAME"

func (reconciler *BrokerServiceInstanceReconciler) controlPlaneSecretName() string {
	return reconciler.instance.Name + "-control-plane" + common.BrokerPropsSuffix
}

// controlPlane is what the broker needs on its command line and in its pod
// to run the control-plane config rendered into the control-plane secret.
type controlPlane struct {
	systemProps   []string
	livenessProbe *corev1.Probe
}

func (reconciler *BrokerServiceInstanceReconciler) processControlPlaneSecret(brokerCr *broker.Broker, validApps []broker.BrokerApp, operandCertSecretName, caSecretName string) (*controlPlane, error) {
	resourceName := types.NamespacedName{
		Namespace: reconciler.instance.Namespace,
		Name:      reconciler.controlPlaneSecretName(),
	}

	// Give each app an identity on the metrics endpoint, next to the control plane.
	appEntries, err := reconciler.appIdentityEntries(validApps)
	if err != nil {
		return nil, err
	}

	data, cp, err := renderControlPlane(reconciler.Client, brokerCr, reconciler.instance.Spec.Env, resourceName.Name, operandCertSecretName, caSecretName, appEntries, queueOwners(validApps, reconciler.log), reconciler.log)
	if err != nil {
		return nil, err
	}

	var desired *corev1.Secret
	obj := reconciler.CloneOfDeployed(reflect.TypeOf(corev1.Secret{}), resourceName.Name)
	if obj != nil {
		desired = obj.(*corev1.Secret)
		desired.Data = data
	} else {
		desired = secrets.NewSecret(resourceName, data, reconciler.dependentLabels())
	}
	reconciler.ensureDependentLabels(desired)
	reconciler.TrackDesired(desired)

	return cp, nil
}

// renderControlPlane renders the control-plane config of a broker, mounted
// from secretName: the jolokia and prometheus agents secured with mTLS, the
// realm that authenticates their clients, the operator, prometheus and each
// app, and the RBAC guarding the mbeans they read.
func renderControlPlane(cl client.Client, brokerCr *broker.Broker, env []corev1.EnvVar, secretName, operandCertSecretName, caSecretName string, appEntries []templates.AppIdentityEntry, appQueues map[string]templates.QueueOwner, logger logr.Logger) (map[string][]byte, *controlPlane, error) {
	caCertSecret, err := common.GetOperatorCASecret(cl, logger)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to get operator ca secret, %w", err)
	}
	caSecretKey, err := common.GetOperatorCASecretKey(cl, caCertSecret, logger)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to get operator ca secret key, %w", err)
	}

	mountPathRoot := path.Join(common.SecretPathBase, secretName)
	certSecretPath := path.Join(common.SecretPathBase, operandCertSecretName)
	caCertPath := path.Join(common.SecretPathBase, caSecretName, caSecretKey)
	brokerName := environments.ResolveBrokerNameFromEnvs(env, brokerCr.Name)

	data := make(map[string][]byte)

	if data["_security.config"], err = templates.Render(templates.Security, templates.SecurityConfig{
		MountPathRoot: mountPathRoot,
	}); err != nil {
		return nil, nil, err
	}

	if data[brokerproperties.JaasConfigKey], err = templates.Render(templates.Login, templates.LoginConfig{
		Realm:         common.HttpAuthenticatorRealm,
		MountPathRoot: mountPathRoot,
		CertUsersKey:  common.GetCertUsersKey(common.HttpAuthenticatorRealm),
		CertRolesKey:  common.GetCertRolesKey(common.HttpAuthenticatorRealm),
	}); err != nil {
		return nil, nil, err
	}

	cns, err := common.ResolveControlPlaneCNsWithLog(cl, brokerCr, logger)
	if err != nil {
		return nil, nil, NewTransientErrorWithCause(broker.DeployedConditionMissingCertReason,
			"control plane certificate not available", err)
	}

	if data[common.GetCertUsersKey(common.HttpAuthenticatorRealm)], err = templates.Render(templates.AppCertUsers, templates.AppCertUsersConfig{
		CertUsersConfig: templates.CertUsersConfig(cns),
		Apps:            appEntries,
	}); err != nil {
		return nil, nil, err
	}

	if data[common.GetCertRolesKey(common.HttpAuthenticatorRealm)], err = templates.Render(templates.AppCertRoles, templates.AppCertRolesConfig{
		Apps: appEntries,
	}); err != nil {
		return nil, nil, err
	}

	if data["aa_restricted.json"], err = brokerproperties.RestrictedConfigData(brokerName); err != nil {
		return nil, nil, err
	}
	if data["aa_rbac.json"], err = brokerproperties.RBACConfigData(); err != nil {
		return nil, nil, err
	}

	if data["_jolokia.config"], err = templates.Render(templates.Jolokia, templates.JolokiaConfig{
		CACertPath:     caCertPath,
		ServerCertPath: path.Join(certSecretPath, "tls.crt"),
		ServerKeyPath:  path.Join(certSecretPath, "tls.key"),
	}); err != nil {
		return nil, nil, err
	}

	if data["_cert.pemcfg"], err = templates.Render(templates.PemCfg, templates.PemCfgConfig{
		Alias:       "alias",
		CertKeyPath: path.Join(certSecretPath, "tls.key"),
		CertCrtPath: path.Join(certSecretPath, "tls.crt"),
	}); err != nil {
		return nil, nil, err
	}

	// Generate prometheus exporter yaml with queue-level metrics
	if data[PrometheusConfigFileName], err = templates.RenderServicePrometheus(templates.ServicePrometheusConfig{
		PemCfgPath:       path.Join(mountPathRoot, "_cert.pemcfg"),
		CATrustStorePath: caCertPath,
		BrokerName:       brokerCr.Name,
	}, appQueues); err != nil {
		return nil, nil, err
	}

	terminationGracePeriodSeconds := int64(60)
	return data, &controlPlane{
		systemProps: []string{
			fmt.Sprintf("-Djava.security.properties=%s/_security.config", mountPathRoot),
			// adapt jolokia and prometheus authentication
			"-DhttpServerAuthenticator.requestSubjectAttribute=org.jolokia.jaasSubject",
			// install mbean server guard
			"-Dlog4j2.disableJmx=true -Djavax.management.builder.initial=org.apache.activemq.artemis.core.server.management.ArtemisRbacMBeanServerBuilder",
			fmt.Sprintf("-javaagent:/opt/agents/jolokia.jar=host=$(%s),config=%s/_jolokia.config", podNameEnvVarName, mountPathRoot),
			fmt.Sprintf("-javaagent:/opt/agents/prometheus.jar=$(%s):8888:%s/%s", podNameEnvVarName, mountPathRoot, PrometheusConfigFileName),
		},
		livenessProbe: &corev1.Probe{
			ProbeHandler: corev1.ProbeHandler{
				Exec: &corev1.ExecAction{
					Command: []string{
						"/bin/bash",
						"-c",
						// use curl with mtls as the broker-cert to pull the status to find start state using dns
						fmt.Sprintf(`export STATEFUL_SET_ORDINAL=${HOSTNAME##*-};curl --cacert %s --cert %s/tls.crt --key %s/tls.key  https://%s:8778/jolokia/read/org.apache.activemq.artemis:broker=%%22%s%%22/Status | grep -w -P "(START|STOPP)(ED|ING)"`, caCertPath, certSecretPath, certSecretPath, common.OrdinalStringFQDNS(brokerCr.Name, brokerCr.Namespace, "$STATEFUL_SET_ORDINAL"), brokerName),
					},
				},
			},
			InitialDelaySeconds:           1,
			TimeoutSeconds:                5,
			PeriodSeconds:                 5,
			SuccessThreshold:              1,
			FailureThreshold:              2,
			TerminationGracePeriodSeconds: &terminationGracePeriodSeconds,
		},
	}, nil
}

// controlPlaneEnv puts the control-plane system properties ahead of any the
// user appends. Kubernetes expands $(POD_NAME) in them, bash would not.
func controlPlaneEnv(userEnv []corev1.EnvVar, systemProps []string) []corev1.EnvVar {
	env := []corev1.EnvVar{{
		Name: podNameEnvVarName,
		ValueFrom: &corev1.EnvVarSource{
			FieldRef: &corev1.ObjectFieldSelector{APIVersion: "v1", FieldPath: "metadata.name"},
		},
	}}
	javaArgs := strings.Join(systemProps, " ")
	for _, e := range userEnv {
		// TODO a JAVA_ARGS_APPEND set with valueFrom is dropped here; keep it under
		// another name and reference it as $(NAME) in ours, or reject it on the service
		// TODO a user POD_NAME declared after ours overrides it in the $(POD_NAME) expansion
		if e.Name == javaArgsAppendEnvVarName {
			javaArgs += " " + e.Value
			continue
		}
		env = append(env, e)
	}
	return append(env, corev1.EnvVar{Name: javaArgsAppendEnvVarName, Value: javaArgs})
}

// appIdentityEntries maps the provisioned apps to their control-plane
// identities, sorted so the rendered secret is stable.
func (reconciler *BrokerServiceInstanceReconciler) appIdentityEntries(validApps []broker.BrokerApp) ([]templates.AppIdentityEntry, error) {
	entries := make([]templates.AppIdentityEntry, 0, len(validApps))
	for i := range validApps {
		app := &validApps[i]

		cn, err := reconciler.appCertCN(app)
		if err != nil {
			return nil, err
		}

		entries = append(entries, templates.AppIdentityEntry{
			Identity:  AppIdentity(app),
			CNPattern: common.EscapeForRegex(cn),
		})
	}

	sort.Slice(entries, func(i, j int) bool { return entries[i].Identity < entries[j].Identity })
	return entries, nil
}

// appCertCN returns the common name of the app's client certificate, found by
// the <app>-app-cert convention, as ResolveControlPlaneCNs does for the other
// control-plane identities.
func (reconciler *BrokerServiceInstanceReconciler) appCertCN(app *broker.BrokerApp) (string, error) {
	secretName := app.Name + common.AppCertSecretSuffix

	secret, err := common.GetNamespacedSecretWithLog(reconciler.Client, secretName, app.Namespace, reconciler.log)
	if err != nil {
		return "", NewTransientErrorWithCause(broker.DeployedConditionMissingCertReason,
			fmt.Sprintf("app cert secret %q not found in namespace %s", secretName, app.Namespace), err)
	}

	subject, err := common.ExtractCertSubjectFromSecret(secret)
	if err != nil {
		return "", fmt.Errorf("failed to extract subject from app cert %s, %w", secretName, err)
	}

	return subject.CommonName, nil
}

func (reconciler *BrokerServiceInstanceReconciler) wasAppEverProvisioned(app *broker.BrokerApp) bool {
	prefix := AppIdentityPrefix(app)
	for _, pa := range reconciler.status.ProvisionedApps {
		if strings.HasPrefix(pa, prefix) {
			return true
		}
	}
	return false
}

// isSubscriptionDrainProvisioned checks whether the enabled=false config for
// removed subscriptions has been deployed by verifying the subscription FQQNs
// are already tracked in the instance's PendingEmpty status from a previous
// reconcile. The AppsProvisioned condition (which compares the secret resource
// version with the broker's applied version) then gates the Jolokia check.
func (reconciler *BrokerServiceInstanceReconciler) isSubscriptionDrainProvisioned(appIdentity string, addressName string, subscriptions []string) bool {
	for _, pe := range reconciler.instance.Status.PendingEmpty {
		if pe.App == appIdentity {
			for _, sub := range subscriptions {
				fqqn := addressName + FQQNSeparator + sub
				if _, tracked := pe.Messages[fqqn]; !tracked {
					return false
				}
			}
			return true
		}
	}
	return false
}

// detectDrainingAddresses compares the current spec addresses against the previously
// deployed capabilities.json to find addresses or subscriptions that were removed.
// Each candidate is annotated with PendingDrainConfig when the drain config change has
// not yet been applied by the broker; the caller gates the Jolokia message-count
// check on isDrainConfigApplied.
func (reconciler *BrokerServiceInstanceReconciler) detectDrainingAddresses(app *broker.BrokerApp, currentTracker *AddressTracker, oldSecretData map[string][]byte) ([]DrainingAddressInfo, error) {
	if !reconciler.wasAppEverProvisioned(app) {
		return nil, nil
	}

	capKey := AppIdentityPrefixed(app, "capabilities.json")
	oldCapData, exists := oldSecretData[capKey]
	if !exists || len(oldCapData) == 0 {
		reconciler.log.Info("provisioned app does not exist in capabilties!", "AppKey", capKey)
		return nil, nil
	}

	var oldCaps brokerproperties.CapabilitiesJSON
	if err := json.Unmarshal(oldCapData, &oldCaps); err != nil {
		return nil, fmt.Errorf("failed to unmarshal old capabilities for app %s: %v", app.Name, err)
	}

	if len(oldCaps.AddressConfigurations) == 0 {
		reconciler.log.Info("no addresses", "AppKey", capKey)
		return nil, nil
	}

	// Build set of currently owned addresses (exclude FQQN entries from the
	// tracker — those are per-queue entries derived from the address config)
	currentOwned := make(map[string]bool)
	for name, config := range currentTracker.names {
		if config.isOwned && !strings.Contains(name, FQQNSeparator) {
			currentOwned[name] = true
		}
	}

	appIdentity := AppIdentity(app)
	var candidates []DrainingAddressInfo
	for name, oldCfg := range oldCaps.AddressConfigurations {
		dai := reconciler.buildDrainCandidate(name, oldCfg, &oldCaps, currentTracker, currentOwned, appIdentity)
		if dai != nil {
			candidates = append(candidates, *dai)
		}
	}

	return candidates, nil
}

func (reconciler *BrokerServiceInstanceReconciler) buildDrainCandidate(
	name string,
	oldCfg *brokerproperties.AddressConfiguration,
	oldCaps *brokerproperties.CapabilitiesJSON,
	currentTracker *AddressTracker,
	currentOwned map[string]bool,
	appIdentity string,
) *DrainingAddressInfo {
	addressStillOwned := currentOwned[name]

	// address was never owned by this app and has no multicast subscriptions — not a drain candidate
	if oldCfg.RoutingTypes == "" && !addressStillOwned && !hasMulticastQueueConfigs(oldCfg) {
		return nil
	}

	dai := DrainingAddressInfo{Address: name, AddressStillOwned: addressStillOwned}
	if addrRoles, ok := oldCaps.SecurityRoles[name]; ok {
		if perms, ok := addrRoles[consumerRole(appIdentity)]; ok && perms.Consume {
			dai.WasConsumer = true
		}
		if !addressStillOwned {
			if perms, ok := addrRoles[producerRole(appIdentity)]; ok && perms.Send {
				dai.PendingDrainConfig = true
			}
		}
	}

	dai.Subscriptions = findRemovedSubscriptions(name, oldCfg, currentTracker)

	if len(dai.Subscriptions) == 0 && (addressStillOwned || oldCfg.RoutingTypes == "") {
		return nil
	}

	dai.MessageCounts = make(map[string]int64)
	if len(dai.Subscriptions) > 0 {
		for _, subName := range dai.Subscriptions {
			dai.MessageCounts[dai.Address+FQQNSeparator+subName] = -1
		}
	} else {
		dai.MessageCounts[dai.Address] = -1
	}

	if addressStillOwned && !reconciler.isSubscriptionDrainProvisioned(appIdentity, name, dai.Subscriptions) {
		dai.PendingDrainConfig = true
	}

	return &dai
}

func hasMulticastQueueConfigs(cfg *brokerproperties.AddressConfiguration) bool {
	for _, qc := range cfg.QueueConfigs {
		if qc.RoutingType == brokerproperties.RoutingTypeMulticast {
			return true
		}
	}
	return false
}

func findRemovedSubscriptions(name string, oldCfg *brokerproperties.AddressConfiguration, currentTracker *AddressTracker) []string {
	if oldCfg.QueueConfigs == nil {
		return nil
	}
	if oldCfg.RoutingTypes != "" && oldCfg.RoutingTypes != brokerproperties.RoutingTypeMulticast {
		return nil
	}
	var removed []string
	for queueName, qc := range oldCfg.QueueConfigs {
		if qc.RoutingType != brokerproperties.RoutingTypeMulticast || queueName == name {
			continue
		}
		fqqn := name + FQQNSeparator + queueName
		if _, exists := currentTracker.names[fqqn]; !exists {
			removed = append(removed, queueName)
		}
	}
	sort.Strings(removed)
	return removed
}

// applyDrainProvisionedTransition manages the AppsProvisioned condition as a
// state machine during drain. The Reason field encodes the current state:
//
//	Synced (True)              → new drain detected   → DrainConfigPending (False)
//	DrainConfigPending (False) → broker confirms       → Synced (True)
//	WaitingForBroker (False)   → broker confirms       → Synced (True)
//	BrokerNotReady (False)     → broker confirms       → Synced (True)
//
// The Synced → DrainConfigPending transition fires whenever the new
// PendingEmpty contains drain entries that were not present in the previous
// reconcile's PendingEmpty — a new app entering drain or an existing app
// gaining additional addresses both require the broker to apply the updated
// secret before Jolokia queries are safe.
func (reconciler *BrokerServiceInstanceReconciler) applyDrainProvisionedTransition(condition *metav1.Condition) {
	if len(reconciler.status.PendingEmpty) == 0 {
		return
	}
	if condition.Status != metav1.ConditionTrue {
		return
	}
	prev := meta.FindStatusCondition(reconciler.instance.Status.Conditions, broker.AppsProvisionedConditionType)
	if prev == nil {
		return
	}
	if prev.Reason == broker.AppsProvisionedConditionDrainPendingReason ||
		prev.Reason == broker.AppsProvisionedConditionWaitingReason ||
		prev.Reason == broker.AppsProvisionedConditionNotReadyReason {
		return
	}
	if !reconciler.hasNewDrainEntries() {
		return
	}
	condition.Status = metav1.ConditionFalse
	condition.Reason = broker.AppsProvisionedConditionDrainPendingReason
	condition.Message = "pending drain config verification"
}

func (reconciler *BrokerServiceInstanceReconciler) hasNewDrainEntries() bool {
	oldByApp := make(map[string]map[string]bool, len(reconciler.instance.Status.PendingEmpty))
	for _, pe := range reconciler.instance.Status.PendingEmpty {
		addrs := make(map[string]bool, len(pe.Messages))
		for addr := range pe.Messages {
			addrs[addr] = true
		}
		oldByApp[pe.App] = addrs
	}
	for _, pe := range reconciler.status.PendingEmpty {
		oldAddrs, exists := oldByApp[pe.App]
		if !exists {
			return true
		}
		for addr := range pe.Messages {
			if !oldAddrs[addr] {
				return true
			}
		}
	}
	return false
}

// isDrainConfigApplied returns true when no candidates are PendingDrainConfig (the
// drain config has been pushed) AND the broker has applied that config. This
// gates the Jolokia message-count check so we only query counts after message
// flow has actually stopped on the broker.
func (reconciler *BrokerServiceInstanceReconciler) isDrainConfigApplied(candidates []DrainingAddressInfo) bool {
	for _, c := range candidates {
		if c.PendingDrainConfig {
			return false
		}
	}
	appsProvisioned := meta.FindStatusCondition(reconciler.instance.Status.Conditions, broker.AppsProvisionedConditionType)
	return appsProvisioned != nil && appsProvisioned.Status == metav1.ConditionTrue
}

// removeFullyDrained checks Jolokia for message counts and returns only
// addresses that still have pending messages.
func (reconciler *BrokerServiceInstanceReconciler) removeFullyDrained(app *broker.BrokerApp, candidates []DrainingAddressInfo) []DrainingAddressInfo {
	drainResults, err := reconciler.checkAddressDrainStatus(context.TODO(), candidates)
	if err != nil {
		reconciler.log.V(1).Info("Error checking address drain status, preserving all candidates",
			"app", app.Name, "error", err)
		return candidates
	}

	var undrained []DrainingAddressInfo
	for _, candidate := range candidates {
		if dr, checked := drainResults[candidate.Address]; checked && dr.drained {
			reconciler.log.V(1).Info("Address drain complete", "app", app.Name, "address", candidate.Address)
		} else {
			reconciler.log.V(1).Info("Address drain in progress", "app", app.Name, "address", candidate.Address)
			if checked {
				candidate.MessageCounts = dr.messageCounts
			}
			undrained = append(undrained, candidate)
		}
	}
	return undrained
}

type DrainingAddressInfo struct {
	Address            string           `json:"address"`
	Subscriptions      []string         `json:"subscriptions,omitempty"`
	WasConsumer        bool             `json:"-"`
	PendingDrainConfig bool             `json:"-"`
	AddressStillOwned  bool             `json:"-"`
	MessageCounts      map[string]int64 `json:"-"`
}

type addressDrainResult struct {
	drained       bool
	messageCounts map[string]int64
}

func (reconciler *BrokerServiceInstanceReconciler) checkAddressDrainStatus(ctx context.Context, addresses []DrainingAddressInfo) (map[string]addressDrainResult, error) {
	brokerCR := &broker.Broker{}
	brokerKey := types.NamespacedName{
		Name:      reconciler.instance.Name,
		Namespace: reconciler.instance.Namespace,
	}
	if err := reconciler.Get(ctx, brokerKey, brokerCR); err != nil {
		return nil, fmt.Errorf("failed to get Broker CR for address drain check: %v", err)
	}

	jkInfos := jolokia_client.GetMinimalJolokiaAgentsForBroker(brokerCR, reconciler.Client, reconciler.log)
	if len(jkInfos) == 0 {
		return nil, fmt.Errorf("no Jolokia agents found for broker %s", brokerKey.Name)
	}

	return evaluateAddressDrainStatus(reconciler.log, jkInfos[0].Artemis, addresses), nil
}

func evaluateAddressDrainStatus(reqLogger logr.Logger, artemis *mgmt.Artemis, addresses []DrainingAddressInfo) map[string]addressDrainResult {
	queueCounts, err := artemis.GetAllQueueMessageCounts()
	if err != nil {
		reqLogger.V(1).Info("Pattern read for queue counts failed, marking all addresses as undrained", "error", err)
	}

	reqLogger.V(1).Info("queue counts", "json", queueCounts)

	var queueCountMap map[string]int64
	if err == nil {
		queueCountMap = make(map[string]int64, len(queueCounts))
		for _, qc := range queueCounts {
			key := qc.Address + "::" + qc.Queue + "::" + qc.RoutingType
			queueCountMap[key] = qc.Count
		}
	}

	result := make(map[string]addressDrainResult, len(addresses))
	for _, addr := range addresses {
		result[addr.Address] = checkAddressDrained(addr, queueCountMap)
		reqLogger.V(1).Info("Address drain status", "address", addr.Address, "drained", result[addr.Address].drained)
	}
	return result
}

func checkAddressDrained(addr DrainingAddressInfo, queueCountMap map[string]int64) addressDrainResult {
	dr := addressDrainResult{messageCounts: make(map[string]int64)}
	if queueCountMap == nil {
		return dr
	}
	dr.drained = true
	if len(addr.Subscriptions) > 0 {
		for _, sub := range addr.Subscriptions {
			key := addr.Address + "::" + sub + "::multicast"
			fqqn := addr.Address + "::" + sub
			if count, found := queueCountMap[key]; found {
				dr.messageCounts[fqqn] = count
				if count > 0 {
					dr.drained = false
				}
			}
		}
	} else {
		key := addr.Address + "::" + addr.Address + "::anycast"
		if count, found := queueCountMap[key]; found {
			dr.messageCounts[addr.Address] = count
			if count > 0 {
				dr.drained = false
			}
		}
	}
	return dr
}

// queueOwners maps every queue the validated apps produce to or consume from to
// the app that owns it, whose namespace its series are labelled with. An
// anycast queue belongs to the app that declares the address, which a
// referencing app names in its AddressRef. A subscription queue is created for
// the subscriber and named by it, so it belongs to the subscriber, whoever owns
// the address.
func queueOwners(validApps []broker.BrokerApp, log logr.Logger) map[string]templates.QueueOwner {
	apps := make([]*broker.BrokerApp, len(validApps))
	for i := range validApps {
		apps[i] = &validApps[i]
	}
	// the first claim wins, so claims are made in a stable order
	sort.Slice(apps, func(i, j int) bool { return AppIdentity(apps[i]) < AppIdentity(apps[j]) })

	owners := make(map[string]templates.QueueOwner)
	claim := func(queue string, owner templates.QueueOwner) {
		if current, found := owners[queue]; found {
			if current != owner {
				log.V(1).Info("queue claimed by more than one app, keeping the first",
					"queue", queue, "kept", current, "ignored", owner)
			}
			return
		}
		owners[queue] = owner
	}

	for _, app := range apps {
		spec := &app.Status.BoundSpec.Spec
		self := templates.QueueOwner{OwnerNamespace: app.Namespace, OwnerApp: app.Name}
		for _, capability := range spec.Capabilities {
			for _, refs := range [][]broker.AddressRef{capability.ConsumerOf, capability.ProducerOf} {
				for _, addressRef := range refs {
					claimQueuesForRef(addressRef, self, claim)
				}
			}
		}
	}

	return owners
}

func claimQueuesForRef(addressRef broker.AddressRef, self templates.QueueOwner, claim func(string, templates.QueueOwner)) {
	if isMulticastAddress(addressRef.PubSub, addressRef.Subscriptions) {
		for _, queueName := range addressRef.Subscriptions {
			claim(addressRef.Address+FQQNSeparator+queueName, self)
		}
		return
	}
	owner := self
	if addressRef.AppName != "" {
		owner.OwnerApp = addressRef.AppName
		if addressRef.AppNamespace != "" {
			owner.OwnerNamespace = addressRef.AppNamespace
		}
	}
	claim(addressRef.Address, owner)
}
