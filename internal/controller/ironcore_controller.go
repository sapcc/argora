// SPDX-FileCopyrightText: 2024 SAP SE or an SAP affiliate company
// SPDX-License-Identifier: Apache-2.0

// Package controller contains Argora operator controllers
package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"slices"
	"strings"
	"time"

	argorav1alpha1 "github.com/sapcc/argora/api/v1alpha1"
	"github.com/sapcc/argora/internal/credentials"
	"github.com/sapcc/argora/internal/netbox"
	"github.com/sapcc/argora/internal/status"

	mmov1alpha1 "github.com/ironcore-dev/metal-maintenance-operator/api/readiness/v1alpha1"
	metalv1alpha1 "github.com/ironcore-dev/metal-operator/api/v1alpha1"
	"github.com/sapcc/go-netbox-go/models"

	"golang.org/x/time/rate"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
)

const (
	bmcProtocolRedfish             = "Redfish"
	bmcPort                        = 443
	readinessCheckTypeServerWiring = "serverwiring"
	clusterImportFinalizer         = "argora.cloud.sap/finalizer"
)

type IronCoreReconciler struct {
	k8sClient         client.Client
	scheme            *runtime.Scheme
	credentials       *credentials.Credentials
	statusHandler     status.ClusterImportStatus
	netBox            netbox.Netbox
	reconcileInterval time.Duration
	readinessChecks   []string
	readinessCheckNS  string
	syncMetalCluster  bool
}

func NewIronCoreReconciler(mgr ctrl.Manager, creds *credentials.Credentials, statusHandler status.ClusterImportStatus, netBox netbox.Netbox, reconcileInterval time.Duration, readinessChecks, readinessCheckNS string, syncMetalCluster bool) *IronCoreReconciler {
	var checks []string
	if readinessChecks != "" {
		checks = strings.Split(readinessChecks, ",")
	}
	return &IronCoreReconciler{
		k8sClient:         mgr.GetClient(),
		scheme:            mgr.GetScheme(),
		credentials:       creds,
		statusHandler:     statusHandler,
		netBox:            netBox,
		reconcileInterval: reconcileInterval,
		readinessChecks:   checks,
		readinessCheckNS:  readinessCheckNS,
		syncMetalCluster:  syncMetalCluster,
	}
}

func (r *IronCoreReconciler) SetupWithManager(mgr ctrl.Manager, rateLimiter RateLimiter) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&argorav1alpha1.ClusterImport{}).
		WithEventFilter(predicate.Or(predicate.GenerationChangedPredicate{}, predicate.AnnotationChangedPredicate{})).
		WithOptions(controller.Options{
			RateLimiter: workqueue.NewTypedMaxOfRateLimiter(
				workqueue.NewTypedItemExponentialFailureRateLimiter[ctrl.Request](rateLimiter.BaseDelay,
					rateLimiter.FailureMaxDelay),
				&workqueue.TypedBucketRateLimiter[ctrl.Request]{
					Limiter: rate.NewLimiter(rate.Limit(rateLimiter.Frequency), rateLimiter.Burst),
				},
			),
		}).
		Named("ironcore").
		Complete(r)
}

// +kubebuilder:rbac:groups=core,resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=core,resources=secrets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=argora.cloud.sap,resources=clusterimports,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=argora.cloud.sap,resources=clusterimports/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=argora.cloud.sap,resources=clusterimports/finalizers,verbs=update
// +kubebuilder:rbac:groups=coordination.k8s.io,resources=leases,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=metal.ironcore.dev,resources=servers,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=metal.ironcore.dev,resources=bmcs,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=metal.ironcore.dev,resources=bmcsecrets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=readiness.metal.ironcore.dev,resources=serverwirings,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=onboarding.metal.ironcore.dev,resources=metalclusters,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=dhcp.metal.ironcore.dev,resources=subnets,verbs=get;list;watch;create;update;patch;delete

func (r *IronCoreReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
	logger.Info("reconciling cluster import")

	clusterImportCR := &argorav1alpha1.ClusterImport{}
	err := r.k8sClient.Get(ctx, req.NamespacedName, clusterImportCR)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		logger.Error(err, "unable to get ClusterImport CR")
		return ctrl.Result{}, err
	}

	if !clusterImportCR.DeletionTimestamp.IsZero() {
		if controllerutil.ContainsFinalizer(clusterImportCR, clusterImportFinalizer) {
			if err := r.handleDeletion(ctx, clusterImportCR); err != nil {
				return ctrl.Result{}, err
			}
			controllerutil.RemoveFinalizer(clusterImportCR, clusterImportFinalizer)
			if err := r.k8sClient.Update(ctx, clusterImportCR); err != nil {
				return ctrl.Result{}, err
			}
		}
		return ctrl.Result{}, nil
	}

	if r.syncMetalCluster && !controllerutil.ContainsFinalizer(clusterImportCR, clusterImportFinalizer) {
		controllerutil.AddFinalizer(clusterImportCR, clusterImportFinalizer)
		if err := r.k8sClient.Update(ctx, clusterImportCR); err != nil {
			return ctrl.Result{}, err
		}
		// Re-fetch to get the updated ResourceVersion before status updates below.
		if err := r.k8sClient.Get(ctx, req.NamespacedName, clusterImportCR); err != nil {
			return ctrl.Result{}, err
		}
	}

	if r.syncMetalCluster {
		err = r.credentials.ReloadNetboxOnly()
	} else {
		err = r.credentials.Reload()
	}
	if err != nil {
		logger.Error(err, "unable to reload credentials")

		r.statusHandler.SetCondition(clusterImportCR, argorav1alpha1.NewReasonWithMessage(argorav1alpha1.ConditionReasonClusterImportFailed))
		if errUpdateStatus := r.statusHandler.UpdateToError(ctx, clusterImportCR, err); errUpdateStatus != nil {
			return ctrl.Result{}, errUpdateStatus
		}

		return ctrl.Result{}, err
	}

	logger.Info("credentials reloaded", "credentials", r.credentials)

	err = r.netBox.Reload(r.credentials.NetboxToken, logger)
	if err != nil {
		logger.Error(err, "unable to reload netbox")

		r.statusHandler.SetCondition(clusterImportCR, argorav1alpha1.NewReasonWithMessage(argorav1alpha1.ConditionReasonClusterImportFailed))
		if errUpdateStatus := r.statusHandler.UpdateToError(ctx, clusterImportCR, err); errUpdateStatus != nil {
			return ctrl.Result{}, errUpdateStatus
		}

		return ctrl.Result{}, err
	}

	activeMetalClusters := make(map[string]struct{})
	for _, clusterSelector := range clusterImportCR.Spec.Clusters {
		err = r.reconcileClusterSelection(ctx, clusterImportCR, clusterSelector, activeMetalClusters)
		if err != nil {
			return ctrl.Result{}, err
		}
	}
	if r.syncMetalCluster {
		if err := r.pruneMetalClusters(ctx, activeMetalClusters, clusterImportCR.Name); err != nil {
			r.statusHandler.SetCondition(clusterImportCR, argorav1alpha1.NewReasonWithMessage(argorav1alpha1.ConditionReasonClusterImportFailed))
			if errUpdateStatus := r.statusHandler.UpdateToError(ctx, clusterImportCR, fmt.Errorf("unable to prune MetalClusters: %w", err)); errUpdateStatus != nil {
				return ctrl.Result{}, errUpdateStatus
			}
			return ctrl.Result{}, err
		}
	}

	r.statusHandler.SetCondition(clusterImportCR, argorav1alpha1.NewReasonWithMessage(argorav1alpha1.ConditionReasonClusterImportSucceeded))
	if errUpdateStatus := r.statusHandler.UpdateToReady(ctx, clusterImportCR); errUpdateStatus != nil {
		return ctrl.Result{}, errUpdateStatus
	}

	return ctrl.Result{RequeueAfter: r.reconcileInterval}, nil
}

// handleDeletion runs cleanup when a ClusterImport is being deleted. In syncMetalCluster mode
// it prunes all argora-managed OOBSubnets and MetalClusters that belong to this import.
func (r *IronCoreReconciler) handleDeletion(ctx context.Context, clusterImportCR *argorav1alpha1.ClusterImport) error {
	if !r.syncMetalCluster {
		return nil
	}
	logger := log.FromContext(ctx)
	logger.Info("handling ClusterImport deletion, pruning OOBSubnets and MetalClusters")

	if err := r.credentials.ReloadNetboxOnly(); err != nil {
		return fmt.Errorf("unable to reload credentials for deletion cleanup: %w", err)
	}
	if err := r.netBox.Reload(r.credentials.NetboxToken, logger); err != nil {
		return fmt.Errorf("unable to reload netbox for deletion cleanup: %w", err)
	}

	for _, clusterSelector := range clusterImportCR.Spec.Clusters {
		clusters, err := r.netBox.Virtualization().GetClustersByNameRegionType(clusterSelector.Name, clusterSelector.Region, clusterSelector.Type)
		if err != nil {
			return fmt.Errorf("unable to find clusters for deletion cleanup (selector %s): %w", clusterSelector.Name, err)
		}
		for _, cluster := range clusters {
			if err := r.pruneOOBSubnets(ctx, map[string][]models.Device{}, cluster.Name); err != nil {
				return fmt.Errorf("unable to prune OOBSubnets for cluster %s: %w", cluster.Name, err)
			}
		}
	}

	if err := r.pruneMetalClusters(ctx, map[string]struct{}{}, clusterImportCR.Name); err != nil {
		return fmt.Errorf("unable to prune MetalClusters for ClusterImport %s: %w", clusterImportCR.Name, err)
	}

	return nil
}

func (r *IronCoreReconciler) reconcileClusterSelection(ctx context.Context, clusterImportCR *argorav1alpha1.ClusterImport, clusterSelector *argorav1alpha1.ClusterSelector, activeMetalClusters map[string]struct{}) error {
	logger := log.FromContext(ctx)
	logger.Info("fetching clusters data", "name", clusterSelector.Name, "region", clusterSelector.Region, "type", clusterSelector.Type)

	clusters, err := r.netBox.Virtualization().GetClustersByNameRegionType(clusterSelector.Name, clusterSelector.Region, clusterSelector.Type)
	if err != nil {
		logger.Error(err, "unable to find clusters in netbox", "name", clusterSelector.Name, "region", clusterSelector.Region, "type", clusterSelector.Type)

		r.statusHandler.SetCondition(clusterImportCR, argorav1alpha1.NewReasonWithMessage(argorav1alpha1.ConditionReasonClusterImportFailed))
		if errUpdateStatus := r.statusHandler.UpdateToError(ctx, clusterImportCR, fmt.Errorf("unable to reconcile cluster: %w", err)); errUpdateStatus != nil {
			return errUpdateStatus
		}

		return err
	}

	for _, cluster := range clusters {
		logger.Info("reconciling cluster", "cluster", cluster.Name, "ID", cluster.ID)

		devices, err := r.netBox.DCIM().GetDevicesByClusterID(cluster.ID)
		if err != nil {
			logger.Error(err, "unable to find devices for cluster", "cluster", cluster.Name, "ID", cluster.ID)

			r.statusHandler.SetCondition(clusterImportCR, argorav1alpha1.NewReasonWithMessage(argorav1alpha1.ConditionReasonClusterImportFailed))
			if errUpdateStatus := r.statusHandler.UpdateToError(ctx, clusterImportCR, fmt.Errorf("unable to reconcile devices on cluster %s (%d): %w", cluster.Name, cluster.ID, err)); errUpdateStatus != nil {
				return errUpdateStatus
			}

			return err
		}

		if r.syncMetalCluster {
			clusterCopy := cluster
			if err = r.reconcileMetalClusterMode(ctx, clusterImportCR.Name, &clusterCopy, devices, r.netBox); err != nil {
				logger.Error(err, "unable to reconcile MetalCluster mode", "cluster", cluster.Name, "ID", cluster.ID)

				r.statusHandler.SetCondition(clusterImportCR, argorav1alpha1.NewReasonWithMessage(argorav1alpha1.ConditionReasonClusterImportFailed))
				if errUpdateStatus := r.statusHandler.UpdateToError(ctx, clusterImportCR, fmt.Errorf("unable to reconcile cluster %s (%d) in MetalCluster mode: %w", cluster.Name, cluster.ID, err)); errUpdateStatus != nil {
					return errUpdateStatus
				}

				return err
			}
			activeMetalClusters[cluster.Name] = struct{}{}
		} else {
			for _, device := range devices {
				err = r.reconcileDevice(ctx, clusterImportCR, clusterSelector, r.netBox, &cluster, &device)
				if err != nil {
					logger.Error(err, "unable to reconcile device", "device", device.Name, "ID", device.ID)

					r.statusHandler.SetCondition(clusterImportCR, argorav1alpha1.NewReasonWithMessage(argorav1alpha1.ConditionReasonClusterImportFailed))
					if errUpdateStatus := r.statusHandler.UpdateToError(ctx, clusterImportCR, fmt.Errorf("unable to reconcile device %s (%d) on cluster %s (%d): %w", device.Name, device.ID, cluster.Name, cluster.ID, err)); errUpdateStatus != nil {
						return errUpdateStatus
					}

					return err
				}
			}
		}
	}

	return nil
}

func (r *IronCoreReconciler) reconcileDevice(ctx context.Context, clusterImportCR *argorav1alpha1.ClusterImport, clusterSelector *argorav1alpha1.ClusterSelector, netBox netbox.Netbox, cluster *models.Cluster, device *models.Device) error {
	logger := log.FromContext(ctx)
	logger.Info("reconciling device", "device", device.Name, "ID", device.ID)

	if device.Status.Value != deviceStatusActive {
		logger.Info("device is not active, will skip", "status", device.Status.Value)
		return nil
	}

	deviceNameParts := strings.Split(device.Name, "-")
	if len(deviceNameParts) != 2 {
		return fmt.Errorf("unable to split in two device name: %s", device.Name)
	}

	region, err := netBox.DCIM().GetRegionForDevice(device)
	if err != nil {
		return fmt.Errorf("unable to get region for device: %w", err)
	}

	oobIP, err := getOobIP(device)
	if err != nil {
		return fmt.Errorf("unable to get OOB IP: %w", err)
	}

	commonLabels := map[string]string{
		"topology.kubernetes.io/region":           region,
		"topology.kubernetes.io/zone":             device.Site.Slug,
		"kubernetes.metal.cloud.sap/cluster":      cluster.Name,
		"kubernetes.metal.cloud.sap/cluster-type": cluster.Type.Slug,
		"kubernetes.metal.cloud.sap/name":         device.Name,
		"kubernetes.metal.cloud.sap/nodename":     deviceNameParts[0],
		"kubernetes.metal.cloud.sap/bb":           deviceNameParts[1],
		"kubernetes.metal.cloud.sap/type":         device.DeviceType.Slug,
		"kubernetes.metal.cloud.sap/role":         device.DeviceRole.Slug,
		"kubernetes.metal.cloud.sap/platform":     device.Platform.Slug,
	}

	bmcSecret, skipped, err := r.reconcileBmcSecret(ctx, clusterImportCR, clusterSelector, device, commonLabels)
	if err != nil {
		return fmt.Errorf("unable to reconcile bmc secret: %w", err)
	}

	bmcObj := &metalv1alpha1.BMC{}
	if err := r.k8sClient.Get(ctx, client.ObjectKey{Name: device.Name}, bmcObj); err == nil {
		if err := r.patchBMCLabels(ctx, bmcObj, commonLabels); err != nil {
			return fmt.Errorf("unable to patch BMC labels: %w", err)
		}

		logger.Info("BMC custom resource already exists, will skip", "bmc", device.Name)

		if slices.Contains(r.readinessChecks, readinessCheckTypeServerWiring) {
			if err := r.reconcileServerWiring(ctx, device, bmcObj); err != nil {
				return fmt.Errorf("unable to reconcile ServerWiring: %w", err)
			}
		}
		return nil
	}

	hostname, err := getRemoteboardHostname(netBox, device)
	if err != nil {
		logger.Info("Unable to get BMC hostname, will continue without it", "error", err)
	} else {
		logger.Info("Got BMC hostname from netbox", "hostname", hostname)
	}

	bmc, err := r.createBmc(ctx, device, oobIP, hostname, bmcSecret, commonLabels)
	if err != nil {
		return fmt.Errorf("unable to create bmc: %w", err)
	}

	logger.Info("created BMC CR", "name", bmc.Name)

	if !skipped {
		if err := r.patchOwnerReference(ctx, bmc, bmcSecret); err != nil {
			return err
		}
	}

	if slices.Contains(r.readinessChecks, readinessCheckTypeServerWiring) {
		if err := r.reconcileServerWiring(ctx, device, bmc); err != nil {
			return fmt.Errorf("unable to reconcile ServerWiring: %w", err)
		}
	}
	return nil
}

func (r *IronCoreReconciler) reconcileBmcSecret(ctx context.Context, clusterImportCR *argorav1alpha1.ClusterImport, clusterSelector *argorav1alpha1.ClusterSelector, device *models.Device, labels map[string]string) (*metalv1alpha1.BMCSecret, bool, error) {
	logger := log.FromContext(ctx)

	user, password, err := r.resolveBMCCredentials(ctx, clusterImportCR, clusterSelector)
	if err != nil {
		return nil, false, fmt.Errorf("unable to resolve BMC credentials: %w", err)
	}

	bmcSecret := &metalv1alpha1.BMCSecret{
		ObjectMeta: ctrl.ObjectMeta{
			Name: device.Name,
		},
	}

	if err := r.k8sClient.Get(ctx, client.ObjectKeyFromObject(bmcSecret), bmcSecret); err == nil {
		if bmcSecret.Annotations[argorav1alpha1.AnnotationIgnore] == annotationValueTrue {
			logger.Info("BMCSecret has ignore annotation, skipping reconciliation", "name", bmcSecret.Name)
			return bmcSecret, true, nil
		}
	}

	result, err := controllerutil.CreateOrUpdate(ctx, r.k8sClient, bmcSecret, func() error {
		bmcSecret.Labels = labels
		bmcSecret.Data = map[string][]byte{
			metalv1alpha1.BMCSecretUsernameKeyName: []byte(user),
			metalv1alpha1.BMCSecretPasswordKeyName: []byte(password),
		}
		return nil
	})
	if err != nil {
		return nil, false, err
	}

	switch result {
	case controllerutil.OperationResultCreated:
		logger.Info("created BMCSecret", "name", bmcSecret.Name)
	case controllerutil.OperationResultUpdated:
		logger.Info("BMCSecret credentials updated", "name", bmcSecret.Name)
	}

	return bmcSecret, false, nil
}

func (r *IronCoreReconciler) resolveBMCCredentials(ctx context.Context, clusterImportCR *argorav1alpha1.ClusterImport, clusterSelector *argorav1alpha1.ClusterSelector) (user, password string, err error) {
	if clusterSelector.BMCCredentialsRef == nil {
		user = r.credentials.BMCUser
		password = r.credentials.BMCPassword
		if user == "" || password == "" {
			return "", "", errors.New("bmc user or password not set")
		}
		return user, password, nil
	}

	secret := &corev1.Secret{}
	key := client.ObjectKey{
		Namespace: clusterImportCR.Namespace,
		Name:      clusterSelector.BMCCredentialsRef.Name,
	}
	if err = r.k8sClient.Get(ctx, key, secret); err != nil {
		return "", "", fmt.Errorf("unable to get BMC credentials secret %q: %w", key.Name, err)
	}

	user = string(secret.Data["bmcUser"])
	password = string(secret.Data["bmcPassword"])
	if user == "" || password == "" {
		return "", "", fmt.Errorf("BMC credentials secret %q is missing required keys (bmcUser, bmcPassword)", key.Name)
	}

	return user, password, nil
}

func (r *IronCoreReconciler) createBmc(ctx context.Context, device *models.Device, oobIP, hostname string, bmcSecret *metalv1alpha1.BMCSecret, labels map[string]string) (*metalv1alpha1.BMC, error) {
	logger := log.FromContext(ctx)

	ip, err := metalv1alpha1.ParseIP(oobIP)
	if err != nil {
		return nil, fmt.Errorf("unable to parse OOB IP: %w", err)
	}

	bmc := &metalv1alpha1.BMC{
		TypeMeta: ctrl.TypeMeta{
			APIVersion: metalv1alpha1.GroupVersion.String(),
			Kind:       "BMC",
		},
		ObjectMeta: ctrl.ObjectMeta{
			Name:   device.Name,
			Labels: labels,
		},
		Spec: metalv1alpha1.BMCSpec{
			Endpoint: &metalv1alpha1.InlineEndpoint{
				IP: ip,
			},
			Protocol: metalv1alpha1.Protocol{
				Name: bmcProtocolRedfish,
				Port: bmcPort,
			},
			BMCSecretRef: corev1.LocalObjectReference{
				Name: bmcSecret.Name,
			},
		},
	}

	if hostname != "" {
		logger.Info("Setting hostname on BMC", "hostname", hostname, "bmcName", bmc.Name)
		bmc.Spec.Hostname = &hostname
	}

	if err := r.k8sClient.Create(ctx, bmc); err != nil {
		if apierrors.IsAlreadyExists(err) {
			logger.Info("BMC already exists", "bmc", bmc.Name)
			return bmc, nil
		}
		return nil, fmt.Errorf("unable to create BMC: %w", err)
	}

	return bmc, nil
}

func (r *IronCoreReconciler) patchOwnerReference(ctx context.Context, bmc *metalv1alpha1.BMC, bmcSecret *metalv1alpha1.BMCSecret) error {
	bmcSecretBase := bmcSecret.DeepCopy()
	if err := controllerutil.SetControllerReference(bmc, bmcSecret, r.scheme); err != nil {
		return fmt.Errorf("unable to set owner reference: %w", err)
	}

	if err := r.k8sClient.Patch(ctx, bmcSecret, client.MergeFrom(bmcSecretBase)); err != nil {
		return fmt.Errorf("unable to patch object: %w", err)
	}

	return nil
}

func getOobIP(device *models.Device) (string, error) {
	oobIP := device.OOBIp.Address
	ip, _, err := net.ParseCIDR(oobIP)

	if err != nil {
		return "", fmt.Errorf("uncable to parse device OOB IP: %w", err)
	}

	return ip.String(), nil
}

func getRemoteboardHostname(netBox netbox.Netbox, device *models.Device) (string, error) {
	iface, err := netBox.DCIM().GetInterfaceForDevice(device, remoteboardInterfaceName)
	if err != nil {
		return "", fmt.Errorf("unable to get remoteboard interface: %w", err)
	}

	ipAddress, err := netBox.IPAM().GetIPAddressForInterface(iface.ID)
	if err != nil {
		return "", fmt.Errorf("unable to get IP address for remoteboard interface: %w", err)
	}

	if ipAddress.DNSName == "" {
		return "", errors.New("no DNS name found for remoteboard IP")
	}

	return ipAddress.DNSName, nil
}

func (r *IronCoreReconciler) patchBMCLabels(ctx context.Context, bmc *metalv1alpha1.BMC, labels map[string]string) error {
	logger := log.FromContext(ctx)
	logger.Info("patching BMC labels", "bmc", bmc.Name)

	bmcBase := bmc.DeepCopy()
	if bmc.Labels == nil {
		bmc.Labels = make(map[string]string)
	}
	maps.Copy(bmc.Labels, labels)

	if err := r.k8sClient.Patch(ctx, bmc, client.MergeFrom(bmcBase)); err != nil {
		logger.Error(err, "failed to patch BMC labels")
		return err
	}

	return nil
}

func (r *IronCoreReconciler) reconcileServerWiring(ctx context.Context, device *models.Device, bmc *metalv1alpha1.BMC) error {
	logger := log.FromContext(ctx)

	ifaces, err := r.netBox.DCIM().GetInterfacesForDevice(device)
	if err != nil {
		return fmt.Errorf("unable to get interfaces for device %s: %w", device.Name, err)
	}

	var interfaces []mmov1alpha1.ExpectedInterface
	for _, iface := range ifaces {
		if iface.MgmtOnly {
			continue
		}
		if strings.ToLower(iface.Type.Value) == interfaceTypeLag {
			continue
		}
		if iface.MacAddress == "" {
			continue
		}
		if iface.Name == remoteboardInterfaceName {
			continue
		}
		expectedIface := mmov1alpha1.ExpectedInterface{
			MACAddress: strings.ToLower(iface.MacAddress),
		}
		if iface.Cable.ID != 0 {
			expectedIface.CarrierStatus = "up"
		}
		interfaces = append(interfaces, expectedIface)
	}

	name := device.Name + "-serverwiring"
	// Only single-system BMCs are supported. Netbox models a device as a single unit with no
	// per-system interface split, so we cannot correctly assign interfaces to individual Redfish
	// systems. Multi-system BMCs must be flagged in Netbox and excluded until proper support is added.
	serverName := device.Name + "-system-0"
	obj := &mmov1alpha1.ServerWiring{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: r.readinessCheckNS,
		},
		Spec: mmov1alpha1.ServerWiringSpec{
			ServerRef: corev1.LocalObjectReference{Name: serverName},
			Network: mmov1alpha1.ExpectedNetworkSpec{
				Interfaces: interfaces,
			},
		},
	}

	existing := &mmov1alpha1.ServerWiring{}
	err = r.k8sClient.Get(ctx, client.ObjectKey{Name: name, Namespace: r.readinessCheckNS}, existing)
	if err != nil {
		if !apierrors.IsNotFound(err) {
			return fmt.Errorf("unable to get ServerWiring %s: %w", name, err)
		}
		if err := controllerutil.SetControllerReference(bmc, obj, r.scheme); err != nil {
			return fmt.Errorf("unable to set owner reference on ServerWiring %s: %w", name, err)
		}
		logger.Info("Creating ServerWiring", "name", name, "namespace", r.readinessCheckNS)
		if err := r.k8sClient.Create(ctx, obj); err != nil {
			return fmt.Errorf("unable to create ServerWiring %s: %w", name, err)
		}
		return nil
	}

	base := existing.DeepCopy()
	existing.Spec.ServerRef = obj.Spec.ServerRef
	existing.Spec.Network = obj.Spec.Network

	if current := metav1.GetControllerOf(existing); current == nil || current.UID != bmc.UID {
		owners := existing.GetOwnerReferences()
		filtered := make([]metav1.OwnerReference, 0, len(owners))
		for _, ref := range owners {
			if ref.Controller == nil || !*ref.Controller {
				filtered = append(filtered, ref)
			}
		}
		existing.SetOwnerReferences(filtered)
		if err := controllerutil.SetControllerReference(bmc, existing, r.scheme); err != nil {
			return fmt.Errorf("unable to set owner reference on ServerWiring %s: %w", name, err)
		}
	}

	if err := r.k8sClient.Patch(ctx, existing, client.MergeFrom(base)); err != nil {
		return fmt.Errorf("unable to patch ServerWiring %s: %w", name, err)
	}
	logger.Info("Patched ServerWiring", "name", name, "namespace", r.readinessCheckNS)
	return nil
}
