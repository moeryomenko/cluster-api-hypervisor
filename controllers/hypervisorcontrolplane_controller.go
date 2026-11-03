/*
Copyright 2026 The cluster-api-hypervisor Authors.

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
	"bytes"
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/util/predicates"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	bootstrapv1alpha1 "github.com/moeryomenko/cluster-api-hypervisor/api/bootstrap/v1alpha1"
	controlplanev1alpha1 "github.com/moeryomenko/cluster-api-hypervisor/api/controlplane/v1alpha1"
	infrastructurev1alpha1 "github.com/moeryomenko/cluster-api-hypervisor/api/v1alpha1"
	"github.com/moeryomenko/cluster-api-hypervisor/internal/config"
	"github.com/moeryomenko/cluster-api-hypervisor/internal/hostagent"
	"github.com/moeryomenko/cluster-api-hypervisor/internal/k8netd"
	"github.com/moeryomenko/cluster-api-hypervisor/internal/mac"
	"github.com/moeryomenko/cluster-api-hypervisor/internal/pki"
)

const (
	// controlPlaneReadyConditionType is the condition type the control plane
	// reports once the workload apiserver is healthy.
	controlPlaneReadyConditionType = "ControlPlaneReady"

	// controlPlaneKubeconfigDataKey is the data key the conventional
	// <cluster>-kubeconfig Secret carries the rendered admin kubeconfig under.
	controlPlaneKubeconfigDataKey = "value"

	// controlPlaneKubeconfigUser is the user entry of the rendered admin
	// kubeconfig.
	controlPlaneKubeconfigUser = "admin"

	// controlPlaneAPIServerPort is the port the workload apiserver serves on.
	controlPlaneAPIServerPort = 6443

	// controlPlaneReadinessPollInterval is the delay before the next apiserver
	// healthz poll while the apiserver is not yet healthy.
	controlPlaneReadinessPollInterval = 30 * time.Second

	// replacementPollInterval is the delay before the next reconcile while a
	// version-driven replacement waits for the old Machine, its bootstrap
	// config, and its HypervisorMachine to be reclaimed.
	replacementPollInterval = 5 * time.Second

	// snapshotsDirName is the directory name under the provider state dir the
	// etcd snapshots captured during control plane replacements live in.
	snapshotsDirName = "snapshots"
)

// +kubebuilder:rbac:groups=controlplane.cluster.x-k8s.io,resources=hypervisorcontrolplanes,verbs=get;list;watch
// +kubebuilder:rbac:groups=controlplane.cluster.x-k8s.io,resources=hypervisorcontrolplanes/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=cluster.x-k8s.io,resources=clusters,verbs=get;list;watch
// +kubebuilder:rbac:groups=cluster.x-k8s.io,resources=machines,verbs=get;list;watch;create;delete
// +kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io,resources=hypervisormachines,verbs=get;list;watch;create;delete
// +kubebuilder:rbac:groups=infrastructure.cluster.x-k8s.io,resources=hypervisormachinetemplates,verbs=get;list;watch
// +kubebuilder:rbac:groups=bootstrap.cluster.x-k8s.io,resources=hypervisorconfigs,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch;create;update;patch

// HypervisorControlPlaneReconciler reconciles a HypervisorControlPlane
// object: it creates the control-plane Machine set (one Machine per replica
// with the control-plane role label), wires every Machine's bootstrap ref to
// a generated HypervisorConfig, and persists the cluster-scoped PKI Secret on
// the first replica. Once the first control-plane Machine's VM is up, it
// polls the workload apiserver and, when healthy, renders the admin
// kubeconfig into the conventional <cluster>-kubeconfig Secret before marking
// the control plane initialized and ready. The config generation, the Machine
// persistence, the PKI generation, and the apiserver healthz poll run behind
// injectable seams, so the reconcile contract is testable without generating
// any RSA key or dialing a real apiserver.
type HypervisorControlPlaneReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder record.EventRecorder

	// NewConfig builds the per-machine bootstrap HypervisorConfig for the
	// Machine named machineName.
	NewConfig func(cp *controlplanev1alpha1.HypervisorControlPlane, machineName string) *bootstrapv1alpha1.HypervisorConfig
	// CreateMachine persists the per-replica CAPI Machine.
	CreateMachine func(ctx context.Context, machine *clusterv1.Machine) (client.Object, error)
	// GeneratePKI produces the cluster-scoped PKI material stored in the
	// conventional <cluster>-pki Secret on the first replica. cpIP is the
	// control-plane internal IP reserved through k8netd; it becomes the
	// apiserver certificate IP SAN.
	GeneratePKI func(cpIP string) (pki.ClusterPKI, error)
	// Agent reserves host networking resources through the authenticated boundary.
	Agent hostagent.HostAgent
	// K8Netd is retained for isolated legacy tests only.
	K8Netd *k8netd.Client
	// CheckAPIServerHealth polls the workload apiserver healthz endpoint at
	// https://host:port with the cluster PKI material and returns nil exactly
	// when the apiserver is healthy. host/port are the published loopback
	// endpoint recorded on the control-plane machine's status.publishedPorts —
	// never the VM internal IP, which has no host route.
	CheckAPIServerHealth func(ctx context.Context, host string, port int32, clientCert, clientKey, caCert []byte) error
	// SeedClusterAdmin grants the workload kubeconfig user (cluster-ca)
	// cluster-admin on the workload cluster once the apiserver is healthy.
	// A fresh workload cluster starts with no RBAC, so the management-plane
	// ClusterResourceSet controller could otherwise never connect to apply
	// the addons (RBAC/Cilium/CoreDNS). The seed mints a system:masters client
	// cert from the workload CA and creates the binding; it also pre-allocates
	// the kube-dns Service (clusterIP 10.96.0.10) so the kubelet clusterDNS
	// is deterministic before node configs render, and patches the workload
	// cilium-config with k8sServiceHost/k8sServicePort pointing at the
	// control-plane IP so Cilium talks to the apiserver directly. nil leaves
	// the cluster un-seeded (used by tests).
	SeedClusterAdmin func(ctx context.Context, serverURL, cpIP string, pk pki.ClusterPKI) error

	// Config is the provider configuration. The state dir is where the etcd
	// snapshots captured before a version-driven Machine replacement are
	// written (<state-dir>/<cluster>/snapshots/).
	Config config.Config

	// CaptureEtcdSnapshot captures one consistent etcd snapshot from the
	// control-plane VM and returns the snapshot bytes. host/port are the
	// published loopback endpoint of the VM's etcd client port recorded on
	// the machine's HypervisorMachine status. Production wiring uses
	// etcdsnap.Capture; tests override it.
	CaptureEtcdSnapshot func(ctx context.Context, host string, port int32) ([]byte, error)
}

// Reconcile moves the current state of the control-plane Machine set towards
// the desired state: it resolves the linked CAPI Cluster (the Cluster whose
// spec.controlPlaneRef names this HypervisorControlPlane), then for every
// replica index creates the deterministic Machine <control-plane-name>-<index>
// when it does not exist yet. Each Machine carries the cluster-name and
// control-plane role labels plus the machineTemplate metadata labels, its
// bootstrap ref points at a generated HypervisorConfig persisted in the
// control plane's namespace with spec.clusterName from the linked Cluster and
// spec.nodeName pinned to the Machine name, its infrastructureRef names the
// concrete HypervisorMachine instantiated from the machineTemplate (created
// idempotently per Machine, owned by the Machine), and it is owned by the
// control plane. The
// cluster-scoped PKI Secret is generated and persisted once on the first
// replica; later reconciles read the existing Secret. Machines beyond the
// desired replica count are deleted, and the replica counters and version are
// reported on the control plane status. Once the first control-plane Machine's
// VM reports an address the reconciler polls the workload apiserver, and when
// healthy renders the admin kubeconfig into the conventional
// <cluster>-kubeconfig Secret and marks the control plane initialized and
// ready; a not-yet-healthy apiserver requeues without error. A missing object
// is a no-op, and a control plane with no linked Cluster is left untouched
// without error. A failing PKI generation or Machine creation surfaces as a
// reconcile error that preserves the underlying error.
func (r *HypervisorControlPlaneReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := ctrl.LoggerFrom(ctx)

	cp := &controlplanev1alpha1.HypervisorControlPlane{}
	if err := r.Get(ctx, req.NamespacedName, cp); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}

		return ctrl.Result{}, fmt.Errorf("get HypervisorControlPlane %q: %w", req.NamespacedName, err)
	}

	cluster, err := r.linkedCluster(ctx, cp)
	if err != nil {
		return ctrl.Result{}, err
	}

	if cluster == nil {
		log.Info("linked Cluster not found, waiting for the Cluster controlPlaneRef")
		return ctrl.Result{}, nil
	}

	replicas := max(cp.Spec.Replicas, 1)

	// Version-driven replacement runs before the creation loop: a drifted
	// Machine must be snapshotted and deleted (and its HypervisorMachine
	// reclaimed) before the deterministic creation loop may recreate it.
	res, err := r.reconcileVersionDrift(ctx, cp, cluster, replicas)
	if err != nil {
		return ctrl.Result{}, err
	}

	if res.RequeueAfter > 0 {
		return res, nil
	}

	for i := range replicas {
		machineName := fmt.Sprintf("%s-%d", cp.Name, i)

		machine := &clusterv1.Machine{}

		err := r.Get(ctx, client.ObjectKey{Namespace: cp.Namespace, Name: machineName}, machine)
		if err != nil && !apierrors.IsNotFound(err) {
			return ctrl.Result{}, fmt.Errorf("get Machine %q: %w", machineName, err)
		}

		if apierrors.IsNotFound(err) {
			// A leftover HypervisorMachine means the teardown of a replaced
			// Machine is still reclaiming (VM stop, disk removal); creating
			// the replacement now would leave the stale VM in place.
			leftover := &infrastructurev1alpha1.HypervisorMachine{}
			if err := r.Get(ctx, client.ObjectKey{Namespace: cp.Namespace, Name: machineName}, leftover); err == nil {
				log.Info("HypervisorMachine of the replaced Machine is still being reclaimed, waiting", "machine", machineName)
				return ctrl.Result{RequeueAfter: replacementPollInterval}, nil
			} else if !apierrors.IsNotFound(err) {
				return ctrl.Result{}, fmt.Errorf("get HypervisorMachine %q: %w", machineName, err)
			}

			if err := r.ensureClusterPKISecret(ctx, cp, cluster); err != nil {
				r.Recorder.Eventf(cp, corev1.EventTypeWarning, "FailedClusterPKI", "failed to ensure cluster PKI Secret: %v", err)
				return ctrl.Result{}, err
			}

			cfg := r.NewConfig(cp, machineName)
			if cfg.Namespace == "" {
				cfg.Namespace = cp.Namespace
			}

			cfg.Spec.ClusterName = cluster.Name
			cfg.Spec.NodeName = machineName
			// A replacement Machine restores the etcd snapshot captured
			// before its predecessor was deleted.
			if rep := cp.Status.Replacement; rep != nil && rep.MachineName == machineName &&
				rep.TargetVersion == cp.Spec.Version {
				cfg.Spec.EtcdSnapshotHostPath = rep.SnapshotPath
			}

			if err := r.Create(ctx, cfg); err != nil && !apierrors.IsAlreadyExists(err) {
				return ctrl.Result{}, fmt.Errorf("create HypervisorConfig %q: %w", client.ObjectKeyFromObject(cfg), err)
			}

			machine, err = r.machineFor(cp, cluster, machineName, cfg)
			if err != nil {
				return ctrl.Result{}, err
			}

			if _, err := r.CreateMachine(ctx, machine); err != nil {
				r.Recorder.Eventf(
					cp,
					corev1.EventTypeWarning,
					"FailedCreateMachine",
					"failed to create Machine %q: %v",
					machineName,
					err,
				)

				return ctrl.Result{}, fmt.Errorf("create Machine %q: %w", machineName, err)
			}
		}

		// The concrete HypervisorMachine is ensured for pre-existing Machines
		// too, so a failed instantiation self-heals on the next reconcile.
		if err := r.ensureHypervisorMachine(ctx, cp, cluster, machine); err != nil {
			return ctrl.Result{}, err
		}
	}

	if err := r.scaleDownMachines(ctx, cp, cluster, replicas); err != nil {
		return ctrl.Result{}, err
	}

	if err := r.updateScaleStatus(ctx, cp, cluster); err != nil {
		return ctrl.Result{}, err
	}

	log.Info("reconciled control-plane Machines", "controlPlane", cp.Name, "replicas", replicas)

	// Readiness and kubeconfig: once the first control-plane Machine's VM
	// reports an address, poll the workload apiserver and, when healthy,
	// render the admin kubeconfig into the conventional <cluster>-kubeconfig
	// Secret and mark the control plane initialized and ready. The kubeconfig
	// keeps reconciling to the currently recorded published endpoint even
	// after the control plane is ready (REQ-009), so a re-allocation reaches
	// consumers within one reconcile. A VM with no address yet, a missing
	// recorded allocation, or an apiserver that is not yet healthy is not an
	// error: the reconcile requeues and keeps polling.
	res, err = r.reconcileReadiness(ctx, cp, cluster)
	if err != nil {
		return ctrl.Result{}, err
	}

	if res.RequeueAfter > 0 {
		return res, nil
	}

	return ctrl.Result{}, nil
}

// linkedCluster resolves the CAPI Cluster whose spec.controlPlaneRef names
// this HypervisorControlPlane, or nil when no such Cluster exists. Clusters
// are matched in the control plane's namespace by the reference name, kind,
// and namespace.
func (r *HypervisorControlPlaneReconciler) linkedCluster(
	ctx context.Context,
	cp *controlplanev1alpha1.HypervisorControlPlane,
) (*clusterv1.Cluster, error) {
	clusters := &clusterv1.ClusterList{}
	if err := r.List(ctx, clusters, client.InNamespace(cp.Namespace)); err != nil {
		return nil, fmt.Errorf("list Clusters in %q: %w", cp.Namespace, err)
	}

	for i := range clusters.Items {
		cluster := &clusters.Items[i]

		ref := cluster.Spec.ControlPlaneRef
		if !ref.IsDefined() || ref.Name != cp.Name {
			continue
		}

		if ref.Kind != "" && ref.Kind != "HypervisorControlPlane" {
			continue
		}

		return cluster, nil
	}

	return nil, nil
}

// ensureClusterPKISecret generates and persists the cluster-scoped PKI in the
// conventional <cluster>-pki Secret in the control plane's namespace, unless
// the Secret already exists. The apiserver SAN input is the cp-0 internal IP
// reserved through k8netd (reserveControlPlaneIP), never a pinned address.
// The data keys are exactly the pki.ClusterPKI field names, so a later
// reconcile reads the existing Secret and never regenerates.
func (r *HypervisorControlPlaneReconciler) ensureClusterPKISecret(
	ctx context.Context,
	cp *controlplanev1alpha1.HypervisorControlPlane,
	cluster *clusterv1.Cluster,
) error {
	key := client.ObjectKey{Namespace: cp.Namespace, Name: cluster.Name + "-pki"}

	secret := &corev1.Secret{}
	if err := r.Get(ctx, key, secret); err == nil {
		return nil
	} else if !apierrors.IsNotFound(err) {
		return fmt.Errorf("get cluster PKI Secret %q: %w", key, err)
	}

	cpIP, err := r.reserveControlPlaneIP(ctx, cp, cluster)
	if err != nil {
		return err
	}

	pk, err := r.GeneratePKI(cpIP)
	if err != nil {
		return fmt.Errorf("generate cluster PKI: %w", err)
	}

	secret = &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
		Data:       clusterPKISecretData(pk),
	}
	if err := r.Create(ctx, secret); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("create cluster PKI Secret %q: %w", key, err)
	}

	return nil
}

// reserveControlPlaneIP reserves the first control-plane Machine's internal
// IP through k8netd before the cluster PKI is generated: the contract
// reserves the control-plane IP before the VM boots so kubeadm/PKI config can
// reference it (REQ-004/REQ-006). The MAC is derived exactly as the machine
// controller derives it for <control-plane-name>-0 — same stable-hash family,
// same cluster and machine names — so the machine controller's later
// AllocateIP for that MAC returns this same reservation (idempotent by MAC).
// The network name is the HypervisorCluster name per the k8netd naming
// contract; a missing infrastructure link is an error so the reconcile
// retries once the link appears.
func (r *HypervisorControlPlaneReconciler) reserveControlPlaneIP(
	ctx context.Context,
	cp *controlplanev1alpha1.HypervisorControlPlane,
	cluster *clusterv1.Cluster,
) (string, error) {
	hc, err := linkedHypervisorCluster(ctx, r.Client, cluster)
	if err != nil {
		return "", err
	}

	if hc == nil {
		return "", fmt.Errorf("reserve control-plane IP: HypervisorCluster for Cluster %q not found", cluster.Name)
	}

	cp0MAC := mac.Derive(cluster.Name, fmt.Sprintf("%s-%d", cp.Name, 0))

	if r.Agent != nil {
		if err := r.Agent.EnsureNetwork(ctx, hostMutation(types.UID("agent"), hc.UID, hc.Generation, "network"), hostagent.NetworkRequest{Name: hc.Name, CIDR: hc.Spec.Network.CIDR}); err != nil {
			return "", fmt.Errorf("ensure control-plane network %q: %w", hc.Name, err)
		}

		// The reservation is recorded against the control plane, and the
		// machine controller reuses it: the agent adopts a reservation whose
		// network and MAC match, so the same address is handed to the Machine
		// that boots this control plane instead of being refused as foreign.
		mutation := hostMutation(types.UID("agent"), cp.UID, cp.Generation, "reserve-control-plane")

		observed, err := r.Agent.EnsurePort(ctx, mutation, hostagent.PortRequest{
			Name:    fmt.Sprintf("%s-0", cp.Name),
			Network: hc.Name,
			MAC:     cp0MAC,
		})
		if err != nil {
			return "", fmt.Errorf("reserve control-plane IP for MAC %q on network %q: %w", cp0MAC, hc.Name, err)
		}

		return observed.IP, nil
	}

	ip, err := r.K8Netd.AllocateIP(ctx, hc.Name, cp0MAC)
	if err != nil {
		return "", fmt.Errorf("reserve control-plane IP for MAC %q on network %q: %w", cp0MAC, hc.Name, err)
	}

	return ip, nil
}

// machineFor builds the CAPI Machine for one replica: the deterministic name
// <control-plane-name>-<index>, the cluster-name and control-plane role
// labels plus the machineTemplate metadata labels, the linked Cluster's name,
// an infrastructureRef naming the concrete HypervisorMachine instantiated
// from the machineTemplate (never the template kind), a bootstrap configRef
// naming the generated HypervisorConfig, and a controller owner reference to
// the control plane.
func (r *HypervisorControlPlaneReconciler) machineFor(
	cp *controlplanev1alpha1.HypervisorControlPlane,
	cluster *clusterv1.Cluster,
	machineName string,
	cfg *bootstrapv1alpha1.HypervisorConfig,
) (*clusterv1.Machine, error) {
	labels := map[string]string{
		clusterv1.ClusterNameLabel:         cluster.Name,
		clusterv1.MachineControlPlaneLabel: "",
	}
	maps.Copy(labels, cp.Spec.MachineTemplate.Metadata.Labels)

	machine := &clusterv1.Machine{
		ObjectMeta: metav1.ObjectMeta{
			Name:      machineName,
			Namespace: cp.Namespace,
			Labels:    labels,
		},
		Spec: clusterv1.MachineSpec{
			ClusterName: cluster.Name,
			// The version stamps both the infra image resolution (the machine
			// controller resolves the boot image from it) and the upgrade
			// drift detection.
			Version: cp.Spec.Version,
			Bootstrap: clusterv1.Bootstrap{
				ConfigRef: clusterv1.ContractVersionedObjectReference{
					APIGroup: bootstrapv1alpha1.GroupVersion.Group,
					Kind:     "HypervisorConfig",
					Name:     cfg.Name,
				},
			},
			InfrastructureRef: clusterv1.ContractVersionedObjectReference{
				APIGroup: infrastructurev1alpha1.GroupVersion.Group,
				Kind:     "HypervisorMachine",
				Name:     machineName,
			},
		},
	}

	if err := controllerutil.SetControllerReference(cp, machine, r.Scheme); err != nil {
		return nil, fmt.Errorf("set controller owner reference on Machine %q: %w", machineName, err)
	}

	return machine, nil
}

// ensureHypervisorMachine instantiates the concrete HypervisorMachine for one
// control-plane Machine: get-or-create named after the Machine, with the spec
// copied from the HypervisorMachineTemplate the control plane's
// machineTemplate.spec.infrastructureRef references — the same template-cloning
// contract core CAPI applies to worker Machines — plus the cluster-name label
// and a controller owner reference to the Machine so the machine controller
// reconciles it. The Machine's infrastructureRef points at this concrete
// object; instantiating it here is what lets the machine controller ever find
// its infrastructure.
func (r *HypervisorControlPlaneReconciler) ensureHypervisorMachine(
	ctx context.Context,
	cp *controlplanev1alpha1.HypervisorControlPlane,
	cluster *clusterv1.Cluster,
	machine *clusterv1.Machine,
) error {
	key := client.ObjectKey{Namespace: cp.Namespace, Name: machine.Name}

	existing := &infrastructurev1alpha1.HypervisorMachine{}
	if err := r.Get(ctx, key, existing); err == nil {
		return nil
	} else if !apierrors.IsNotFound(err) {
		return fmt.Errorf("get HypervisorMachine %q: %w", machine.Name, err)
	}

	ref := cp.Spec.MachineTemplate.Spec.InfrastructureRef

	tmpl := &infrastructurev1alpha1.HypervisorMachineTemplate{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: cp.Namespace, Name: ref.Name}, tmpl); err != nil {
		return fmt.Errorf(
			"get HypervisorMachineTemplate %q: %w",
			client.ObjectKey{Namespace: cp.Namespace, Name: ref.Name},
			err,
		)
	}

	labels := map[string]string{}
	maps.Copy(labels, tmpl.Spec.Template.ObjectMeta.Labels)
	maps.Copy(labels, machine.Labels)
	labels[clusterv1.ClusterNameLabel] = cluster.Name

	groupKind := ref.Kind
	if ref.APIGroup != "" {
		groupKind = groupKind + "." + ref.APIGroup
	}

	hm := &infrastructurev1alpha1.HypervisorMachine{
		ObjectMeta: metav1.ObjectMeta{
			Name:      machine.Name,
			Namespace: cp.Namespace,
			Labels:    labels,
			Annotations: map[string]string{
				clusterv1.TemplateClonedFromNameAnnotation:      ref.Name,
				clusterv1.TemplateClonedFromGroupKindAnnotation: groupKind,
			},
		},
		Spec: tmpl.Spec.Template.Spec,
	}
	hm.Spec.ClusterName = cluster.Name

	if err := controllerutil.SetControllerReference(machine, hm, r.Scheme); err != nil {
		return fmt.Errorf("set controller owner reference on HypervisorMachine %q: %w", machine.Name, err)
	}

	if err := r.Create(ctx, hm); err != nil && !apierrors.IsAlreadyExists(err) {
		r.Recorder.Eventf(
			cp,
			corev1.EventTypeWarning,
			"FailedCreateHypervisorMachine",
			"failed to create HypervisorMachine %q: %v",
			machine.Name,
			err,
		)

		return fmt.Errorf("create HypervisorMachine %q: %w", machine.Name, err)
	}

	return nil
}

// controlPlaneMachines lists the control-plane Machines of the linked Cluster:
// the Machines in the control plane's namespace carrying the cluster-name and
// control-plane role labels.
func (r *HypervisorControlPlaneReconciler) controlPlaneMachines(
	ctx context.Context,
	cp *controlplanev1alpha1.HypervisorControlPlane,
	cluster *clusterv1.Cluster,
) ([]clusterv1.Machine, error) {
	machines := &clusterv1.MachineList{}
	if err := r.List(ctx, machines, client.InNamespace(cp.Namespace), client.MatchingLabels(map[string]string{
		clusterv1.ClusterNameLabel:         cluster.Name,
		clusterv1.MachineControlPlaneLabel: "",
	})); err != nil {
		return nil, fmt.Errorf("list control-plane Machines in %q: %w", cp.Namespace, err)
	}

	return machines.Items, nil
}

// controlPlaneMachineIndex parses the deterministic replica index from a
// Machine name <control-plane-name>-<index> and reports whether the name
// follows the pattern.
func controlPlaneMachineIndex(machineName, cpName string) (int32, bool) {
	prefix := cpName + "-"
	if !strings.HasPrefix(machineName, prefix) {
		return 0, false
	}

	index, err := strconv.ParseInt(strings.TrimPrefix(machineName, prefix), 10, 32)
	if err != nil {
		return 0, false
	}

	return int32(index), true
}

// scaleDownMachines deletes the surplus control-plane Machines: every Machine
// whose deterministic name <control-plane-name>-<index> carries an index at or
// above the desired replica count. The retained Machines and their bootstrap
// configs are left untouched.
func (r *HypervisorControlPlaneReconciler) scaleDownMachines(
	ctx context.Context,
	cp *controlplanev1alpha1.HypervisorControlPlane,
	cluster *clusterv1.Cluster,
	replicas int32,
) error {
	machines, err := r.controlPlaneMachines(ctx, cp, cluster)
	if err != nil {
		return err
	}

	for i := range machines {
		machine := &machines[i]

		index, ok := controlPlaneMachineIndex(machine.Name, cp.Name)
		if !ok || index < replicas {
			continue
		}

		if err := r.Delete(ctx, machine); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("delete surplus Machine %q: %w", machine.Name, err)
		}

		r.Recorder.Eventf(cp, corev1.EventTypeNormal, "DeletedMachine", "deleted surplus Machine %q", machine.Name)
	}

	return nil
}

// reconcileVersionDrift drives the version-driven replace-in-place rolling of
// the control plane Machines: a Machine whose spec.version differs from the
// control plane's desired version is replaced one at a time, highest index
// first. Replacement captures a consistent etcd snapshot through the
// machine's published etcd client port, persists it under the provider state
// dir, records the operation on the control plane status, then deletes the
// Machine, its bootstrap config, and its HypervisorMachine; the deterministic
// creation loop recreates the Machine at the new version with a bootstrap
// config that restores the snapshot before etcd starts. Machines created
// before this contract carried no version and are never treated as drifted,
// so enabling version-driven rolling never mass-replaces a pre-existing
// control plane. The state machine returns a requeue result while a
// replacement is in flight (deletion in progress, snapshot captured) and a
// zero result once no drift remains.
func (r *HypervisorControlPlaneReconciler) reconcileVersionDrift(
	ctx context.Context,
	cp *controlplanev1alpha1.HypervisorControlPlane,
	cluster *clusterv1.Cluster,
	replicas int32,
) (ctrl.Result, error) {
	if cp.Spec.Version == "" {
		return ctrl.Result{}, nil
	}

	machines, err := r.controlPlaneMachines(ctx, cp, cluster)
	if err != nil {
		return ctrl.Result{}, err
	}

	// Replace the highest-index drifted Machine first so the lowest-index
	// (etcd/bootstrap-carrying) Machine is replaced last.
	var (
		drifted    *clusterv1.Machine
		driftIndex int32
	)

	for i := range machines {
		machine := &machines[i]
		if !machineDrifted(machine, cp.Spec.Version) {
			continue
		}

		index, ok := controlPlaneMachineIndex(machine.Name, cp.Name)
		if !ok || index >= replicas {
			continue
		}

		if drifted == nil || index > driftIndex {
			drifted = machine
			driftIndex = index
		}
	}

	if drifted != nil {
		rep := cp.Status.Replacement
		if rep == nil || rep.MachineName != drifted.Name || rep.TargetVersion != cp.Spec.Version {
			return r.captureReplacementSnapshot(ctx, cp, cluster, drifted)
		}

		return r.deleteReplacedMachine(ctx, cp, drifted)
	}

	// No drift remains. A recorded replacement whose Machine is back at the
	// desired version is finished; a missing Machine proceeds to the creation
	// loop below, which recreates it from the recorded snapshot.
	if rep := cp.Status.Replacement; rep != nil {
		machine := &clusterv1.Machine{}

		err := r.Get(ctx, client.ObjectKey{Namespace: cp.Namespace, Name: rep.MachineName}, machine)
		if err != nil && !apierrors.IsNotFound(err) {
			return ctrl.Result{}, fmt.Errorf("get replaced Machine %q: %w", rep.MachineName, err)
		}

		if err == nil {
			if machineDrifted(machine, cp.Spec.Version) {
				return ctrl.Result{}, nil
			}

			cp.Status.Replacement = nil
			if err := r.Status().Update(ctx, cp); err != nil {
				return ctrl.Result{}, fmt.Errorf("clear HypervisorControlPlane replacement status: %w", err)
			}
		}
	}

	return ctrl.Result{}, nil
}

// machineDrifted reports whether a Machine's version differs from the desired
// version. A Machine without a version (created before version stamping
// existed) is never drifted.
func machineDrifted(machine *clusterv1.Machine, desiredVersion string) bool {
	return machine.Spec.Version != "" && machine.Spec.Version != desiredVersion
}

// captureReplacementSnapshot captures the etcd snapshot of the control-plane
// Machine about to be replaced: it resolves the machine's published etcd
// client host port, captures the snapshot through the seam, persists it under
// <state-dir>/<cluster>/snapshots/<machine>-<version>.db, records the
// operation on the control plane status, and requeues so the next reconcile
// performs the deletion.
func (r *HypervisorControlPlaneReconciler) captureReplacementSnapshot(
	ctx context.Context,
	cp *controlplanev1alpha1.HypervisorControlPlane,
	cluster *clusterv1.Cluster,
	machine *clusterv1.Machine,
) (ctrl.Result, error) {
	if r.CaptureEtcdSnapshot == nil {
		return ctrl.Result{}, fmt.Errorf(
			"control plane Machine %q must be replaced to version %q but the etcd snapshot seam is not wired",
			machine.Name, cp.Spec.Version,
		)
	}

	hm := &infrastructurev1alpha1.HypervisorMachine{}

	key := client.ObjectKey{Namespace: cp.Namespace, Name: machine.Name}
	if err := r.Get(ctx, key, hm); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{RequeueAfter: replacementPollInterval}, nil
		}

		return ctrl.Result{}, fmt.Errorf("get HypervisorMachine %q: %w", machine.Name, err)
	}

	hostPort, ok := publishedHostPort(hm.Status.PublishedPorts, controlPlaneEtcdClientPort)
	if !ok {
		return ctrl.Result{RequeueAfter: replacementPollInterval}, nil
	}

	snapshot, err := r.CaptureEtcdSnapshot(ctx, "127.0.0.1", hostPort)
	if err != nil {
		r.Recorder.Eventf(
			cp,
			corev1.EventTypeWarning,
			"FailedEtcdSnapshot",
			"failed to capture etcd snapshot for %q: %v",
			machine.Name,
			err,
		)

		return ctrl.Result{}, fmt.Errorf("capture etcd snapshot for %q: %w", machine.Name, err)
	}

	snapshotPath, err := writeEtcdSnapshot(r.Config.StateDir, cluster.Name, machine.Name, cp.Spec.Version, snapshot)
	if err != nil {
		return ctrl.Result{}, err
	}

	cp.Status.Replacement = &controlplanev1alpha1.ControlPlaneReplacementStatus{
		MachineName:   machine.Name,
		TargetVersion: cp.Spec.Version,
		SnapshotPath:  snapshotPath,
	}
	if err := r.Status().Update(ctx, cp); err != nil {
		return ctrl.Result{}, fmt.Errorf("record HypervisorControlPlane replacement status: %w", err)
	}

	r.Recorder.Eventf(cp, corev1.EventTypeNormal, "EtcdSnapshotCaptured",
		"captured etcd snapshot for Machine %q at %q", machine.Name, snapshotPath)

	return ctrl.Result{RequeueAfter: replacementPollInterval}, nil
}

// deleteReplacedMachine deletes the Machine being replaced together with its
// bootstrap config and HypervisorMachine. The three deletes are idempotent:
// NotFound is tolerated, and the deletion reconcile of the HypervisorMachine
// stops the VM and removes its disks before dropping the finalizer. The
// reconcile requeues until the Machine (and its HypervisorMachine) are gone,
// at which point the creation loop recreates the Machine at the desired
// version with a bootstrap config that restores the recorded snapshot.
func (r *HypervisorControlPlaneReconciler) deleteReplacedMachine(
	ctx context.Context,
	cp *controlplanev1alpha1.HypervisorControlPlane,
	machine *clusterv1.Machine,
) (ctrl.Result, error) {
	cfgName := machine.Name + "-config"

	if err := r.Delete(ctx, machine); err != nil && !apierrors.IsNotFound(err) {
		return ctrl.Result{}, fmt.Errorf("delete replaced Machine %q: %w", machine.Name, err)
	}

	cfg := &bootstrapv1alpha1.HypervisorConfig{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: cp.Namespace, Name: cfgName}, cfg); err == nil {
		if err := r.Delete(ctx, cfg); err != nil && !apierrors.IsNotFound(err) {
			return ctrl.Result{}, fmt.Errorf("delete bootstrap config %q: %w", cfgName, err)
		}
	} else if !apierrors.IsNotFound(err) {
		return ctrl.Result{}, fmt.Errorf("get bootstrap config %q: %w", cfgName, err)
	}

	hm := &infrastructurev1alpha1.HypervisorMachine{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: cp.Namespace, Name: machine.Name}, hm); err == nil {
		if err := r.Delete(ctx, hm); err != nil && !apierrors.IsNotFound(err) {
			return ctrl.Result{}, fmt.Errorf("delete HypervisorMachine %q: %w", machine.Name, err)
		}
	} else if !apierrors.IsNotFound(err) {
		return ctrl.Result{}, fmt.Errorf("get HypervisorMachine %q: %w", machine.Name, err)
	}

	return ctrl.Result{RequeueAfter: replacementPollInterval}, nil
}

// writeEtcdSnapshot persists snapshot bytes under
// <state-dir>/<cluster>/snapshots/<machine>-<version>.db, creating the
// directories as needed, and returns the path. An empty state dir is an
// error: the snapshot is the only copy of the workload cluster's state.
func writeEtcdSnapshot(stateDir, clusterName, machineName, version string, snapshot []byte) (string, error) {
	if stateDir == "" {
		return "", fmt.Errorf("provider state dir is empty; cannot persist the etcd snapshot for %q", machineName)
	}

	path := filepath.Join(stateDir, clusterName, snapshotsDirName, fmt.Sprintf("%s-%s.db", machineName, version))
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", fmt.Errorf("create snapshot dir for %q: %w", machineName, err)
	}

	if err := os.WriteFile(path, snapshot, 0o600); err != nil {
		return "", fmt.Errorf("write etcd snapshot %q: %w", path, err)
	}

	return path, nil
}

// machineReplicaCounts counts the created control-plane Machines and how many
// of them are ready: a Machine counts as ready when its linked
// HypervisorMachine reports the VM ready.
func (r *HypervisorControlPlaneReconciler) machineReplicaCounts(
	ctx context.Context,
	cp *controlplanev1alpha1.HypervisorControlPlane,
	cluster *clusterv1.Cluster,
) (created, ready int32, err error) {
	machines, err := r.controlPlaneMachines(ctx, cp, cluster)
	if err != nil {
		return 0, 0, err
	}

	created = int32(len(machines))
	for i := range machines {
		hm := &infrastructurev1alpha1.HypervisorMachine{}
		if err := r.Get(ctx, client.ObjectKey{Namespace: cp.Namespace, Name: machines[i].Name}, hm); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}

			return 0, 0, fmt.Errorf("get HypervisorMachine %q: %w", machines[i].Name, err)
		}

		if hm.Status.Ready {
			ready++
		}
	}

	return created, ready, nil
}

// updateScaleStatus reports the control-plane replica counters and version on
// the control plane status: status.replicas and status.updatedReplicas equal
// the created Machine count, status.readyReplicas equals the count of Machines
// whose linked VM is ready, status.unavailableReplicas equals the difference,
// and status.version mirrors spec.version. The write is idempotent across
// reconciles and re-pins after a scale-down.
func (r *HypervisorControlPlaneReconciler) updateScaleStatus(
	ctx context.Context,
	cp *controlplanev1alpha1.HypervisorControlPlane,
	cluster *clusterv1.Cluster,
) error {
	created, ready, err := r.machineReplicaCounts(ctx, cp, cluster)
	if err != nil {
		return err
	}

	version := cp.Spec.Version
	cp.Status.Replicas = created
	cp.Status.UpdatedReplicas = created
	cp.Status.ReadyReplicas = ready
	cp.Status.UnavailableReplicas = created - ready
	cp.Status.Version = &version

	if err := r.Status().Update(ctx, cp); err != nil {
		return fmt.Errorf("update HypervisorControlPlane scale status: %w", err)
	}

	return nil
}

// SetupWithManager sets up the controller with the Manager, watching the
// primary HypervisorControlPlane kind, the Machines it owns, and the CAPI
// Cluster objects that link to control planes. The optional controller
// options are applied to the underlying controller in order, so a caller can
// tune e.g. the maximum concurrent reconciles.
func (r *HypervisorControlPlaneReconciler) SetupWithManager(mgr ctrl.Manager, opts ...controller.Options) error {
	log := ctrl.Log.WithName("hypervisorcontrolplane-controller")

	builder := ctrl.NewControllerManagedBy(mgr)
	for _, options := range opts {
		builder = builder.WithOptions(options)
	}

	return builder.
		For(&controlplanev1alpha1.HypervisorControlPlane{}).
		WithEventFilter(predicates.ResourceNotPausedAndHasFilterLabel(mgr.GetScheme(), log, "")).
		Owns(&clusterv1.Machine{}).
		Watches(
			&clusterv1.Cluster{},
			handler.EnqueueRequestsFromMapFunc(r.clusterToHypervisorControlPlane),
		).
		Complete(r)
}

// clusterToHypervisorControlPlane maps a CAPI Cluster event to the control
// plane its spec.controlPlaneRef names.
func (r *HypervisorControlPlaneReconciler) clusterToHypervisorControlPlane(
	_ context.Context,
	obj client.Object,
) []reconcile.Request {
	cluster, ok := obj.(*clusterv1.Cluster)
	if !ok {
		return nil
	}

	ref := cluster.Spec.ControlPlaneRef
	if !ref.IsDefined() || ref.Kind != "HypervisorControlPlane" || ref.Name == "" {
		return nil
	}

	return []reconcile.Request{{
		NamespacedName: client.ObjectKey{Namespace: cluster.Namespace, Name: ref.Name},
	}}
}

// reconcileReadiness advances the control-plane readiness contract: it
// resolves the first control-plane Machine and its linked HypervisorMachine,
// and once the VM reports an InternalIP it reads the 6443 allocation recorded
// on status.publishedPorts — a machine without one requeues, there is no
// fallback to the VM IP because the host has no route into the k8netd L2
// segment. The workload apiserver healthz endpoint is polled through the
// CheckAPIServerHealth seam at https://host.containers.internal:<hostPort> with the cluster\n// PKI material. A healthy poll renders the admin kubeconfig into the
// conventional <cluster>-kubeconfig Secret with the same server URL (REQ-009)
// and marks the control plane initialized and ready. After readiness, the
// kubeconfig keeps reconciling to the currently recorded allocation so a
// changed endpoint updates the existing Secret in place. A VM with no address
// yet, no recorded allocation, or an apiserver that is not yet healthy is not
// an error: the reconcile requeues after controlPlaneReadinessPollInterval so
// the later boot is eventually noticed.
func (r *HypervisorControlPlaneReconciler) reconcileReadiness(
	ctx context.Context,
	cp *controlplanev1alpha1.HypervisorControlPlane,
	cluster *clusterv1.Cluster,
) (ctrl.Result, error) {
	log := ctrl.LoggerFrom(ctx)

	machine, err := r.firstControlPlaneMachine(ctx, cp, cluster)
	if err != nil {
		return ctrl.Result{}, err
	}

	if machine == nil {
		log.Info("control-plane Machine not created yet, waiting", "controlPlane", cp.Name)
		return ctrl.Result{RequeueAfter: controlPlaneReadinessPollInterval}, nil
	}

	hm := &infrastructurev1alpha1.HypervisorMachine{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: cp.Namespace, Name: machine.Name}, hm); err != nil {
		if apierrors.IsNotFound(err) {
			log.Info("linked HypervisorMachine not found, waiting for the VM", "machine", machine.Name)
			return ctrl.Result{RequeueAfter: controlPlaneReadinessPollInterval}, nil
		}

		return ctrl.Result{}, fmt.Errorf("get HypervisorMachine %q: %w", machine.Name, err)
	}

	cpIP := internalIPAddress(hm.Status.Addresses)
	if cpIP == "" {
		log.Info("control-plane VM has no InternalIP address yet, waiting", "machine", machine.Name)
		return ctrl.Result{RequeueAfter: controlPlaneReadinessPollInterval}, nil
	}

	apiHostPort, ok := publishedHostPort(hm.Status.PublishedPorts, controlPlaneAPIServerPort)
	if !ok {
		log.Info("control-plane VM has no recorded apiserver port allocation yet, waiting", "machine", machine.Name)
		return ctrl.Result{RequeueAfter: controlPlaneReadinessPollInterval}, nil
	}

	pk, err := r.clusterPKI(ctx, cp, cluster)
	if err != nil {
		return ctrl.Result{}, err
	}

	serverURL := fmt.Sprintf("https://%s:%d", "host.containers.internal", apiHostPort)

	if !cp.Status.Ready {
		if r.CheckAPIServerHealth == nil {
			log.Info("apiserver healthz seam not wired, waiting", "controlPlane", cp.Name)
			return ctrl.Result{RequeueAfter: controlPlaneReadinessPollInterval}, nil
		}

		if err := r.CheckAPIServerHealth(ctx, "host.containers.internal", apiHostPort, pk.CA, pk.CAKey, pk.CA); err != nil {
			log.Info("workload apiserver not healthy yet, waiting", "endpoint", serverURL, "error", err)
			return ctrl.Result{RequeueAfter: controlPlaneReadinessPollInterval}, nil
		}
	}

	if err := r.ensureKubeconfigSecret(ctx, cp, cluster, serverURL, pk); err != nil {
		return ctrl.Result{}, err
	}

	// Seed the workload cluster's initial RBAC so the management-plane
	// addons controller can connect and apply the ClusterResourceSets. The
	// kubeconfig user (cluster-ca) is granted cluster-admin; without this a
	// fresh workload cluster is unreachable by the clustercache (no admin to
	// bootstrap) and the cluster never becomes Ready.
	if r.SeedClusterAdmin != nil {
		if err := r.SeedClusterAdmin(ctx, serverURL, cpIP, pk); err != nil {
			log.Error(err, "failed to seed workload cluster admin RBAC", "server", serverURL)
			return ctrl.Result{}, err
		}
	}

	if !cp.Status.Ready {
		cp.Status.Initialized = true
		// v1beta2 contract path, written in tandem with the deprecated flat
		// status.initialized field: the cluster controller reads
		// status.initialization.controlPlaneInitialized.
		controlPlaneInitialized := true
		cp.Status.Initialization.ControlPlaneInitialized = &controlPlaneInitialized
		cp.Status.Ready = true
		markControlPlaneReady(cp, metav1.ConditionTrue, "ControlPlaneReady", "control plane apiserver is healthy")

		if err := r.Status().Update(ctx, cp); err != nil {
			return ctrl.Result{}, fmt.Errorf("update HypervisorControlPlane readiness status: %w", err)
		}

		log.Info("control plane initialized and ready", "controlPlane", cp.Name, "server", serverURL)
	}

	return ctrl.Result{}, nil
}

// firstControlPlaneMachine resolves the first control-plane Machine of the
// linked Cluster: the lexically first Machine carrying the cluster-name and
// control-plane role labels. It returns nil while no such Machine exists.
func (r *HypervisorControlPlaneReconciler) firstControlPlaneMachine(
	ctx context.Context,
	cp *controlplanev1alpha1.HypervisorControlPlane,
	cluster *clusterv1.Cluster,
) (*clusterv1.Machine, error) {
	machines, err := r.controlPlaneMachines(ctx, cp, cluster)
	if err != nil {
		return nil, err
	}

	if len(machines) == 0 {
		return nil, nil
	}

	sort.Slice(machines, func(i, j int) bool {
		return machines[i].Name < machines[j].Name
	})

	return &machines[0], nil
}

// internalIPAddress returns the first InternalIP machine address, or "" when
// the machine reports no such address yet.
func internalIPAddress(addresses []clusterv1.MachineAddress) string {
	for _, addr := range addresses {
		if addr.Type == clusterv1.MachineInternalIP {
			return addr.Address
		}
	}

	return ""
}

// clusterPKI reads the cluster-scoped PKI material from the conventional
// <cluster>-pki Secret in the control plane's namespace.
func (r *HypervisorControlPlaneReconciler) clusterPKI(
	ctx context.Context,
	cp *controlplanev1alpha1.HypervisorControlPlane,
	cluster *clusterv1.Cluster,
) (pki.ClusterPKI, error) {
	key := client.ObjectKey{Namespace: cp.Namespace, Name: cluster.Name + "-pki"}

	secret := &corev1.Secret{}
	if err := r.Get(ctx, key, secret); err != nil {
		return pki.ClusterPKI{}, fmt.Errorf("get cluster PKI Secret %q: %w", key, err)
	}

	pk, err := decodeClusterPKI(secret.Data)
	if err != nil {
		return pki.ClusterPKI{}, fmt.Errorf("read stored cluster PKI Secret %q: %w", key, err)
	}

	return pk, nil
}

// ensureKubeconfigSecret reconciles the conventional <cluster>-kubeconfig
// Secret to the current server URL: it creates the Secret in the control
// plane's namespace under the "value" data key when absent, and updates the
// existing Secret's data value in place when the rendered document changes —
// write-once semantics become reconcile-to-current, so a re-allocation of the
// published apiserver port reaches consumers within one reconcile (REQ-009).
func (r *HypervisorControlPlaneReconciler) ensureKubeconfigSecret(
	ctx context.Context,
	cp *controlplanev1alpha1.HypervisorControlPlane,
	cluster *clusterv1.Cluster,
	serverURL string,
	pk pki.ClusterPKI,
) error {
	key := client.ObjectKey{Namespace: cp.Namespace, Name: cluster.Name + "-kubeconfig"}

	data, err := pki.RenderKubeconfig(pk.CA, serverURL, controlPlaneKubeconfigUser, pk.CA, pk.CAKey)
	if err != nil {
		return fmt.Errorf("render admin kubeconfig: %w", err)
	}

	secret := &corev1.Secret{}
	switch err := r.Get(ctx, key, secret); {
	case apierrors.IsNotFound(err):
		secret = &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      key.Name,
				Namespace: key.Namespace,
				Labels: map[string]string{
					clusterv1.ClusterNameLabel: cluster.Name,
				},
			},
			Data: map[string][]byte{controlPlaneKubeconfigDataKey: data},
		}
		if err := r.Create(ctx, secret); err != nil && !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("create kubeconfig Secret %q: %w", key, err)
		}

		return nil
	case err != nil:
		return fmt.Errorf("get kubeconfig Secret %q: %w", key, err)
	}

	// Ensure the cluster-name label is present (handles secrets created
	// before this fix). CAPI core's secret cache filters by this label.
	if secret.Labels == nil {
		secret.Labels = map[string]string{}
	}

	if _, exists := secret.Labels[clusterv1.ClusterNameLabel]; !exists {
		secret.Labels[clusterv1.ClusterNameLabel] = cluster.Name
	}

	if bytes.Equal(secret.Data[controlPlaneKubeconfigDataKey], data) &&
		secret.Labels[clusterv1.ClusterNameLabel] == cluster.Name {
		return nil
	}

	if secret.Data == nil {
		secret.Data = map[string][]byte{}
	}

	secret.Data[controlPlaneKubeconfigDataKey] = data
	if err := r.Update(ctx, secret); err != nil {
		return fmt.Errorf("update kubeconfig Secret %q: %w", key, err)
	}

	return nil
}

// markControlPlaneReady upserts the ControlPlaneReady condition on the control
// plane status with the given status, preserving any other conditions.
func markControlPlaneReady(
	cp *controlplanev1alpha1.HypervisorControlPlane,
	status metav1.ConditionStatus,
	reason, message string,
) {
	meta.SetStatusCondition(&cp.Status.Conditions, metav1.Condition{
		Type:    controlPlaneReadyConditionType,
		Status:  status,
		Reason:  reason,
		Message: message,
	})
}
