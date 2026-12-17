//go:build e2e

/*
 * Copyright (C) 2025-2026, Advanced Micro Devices, Inc. All rights reserved.
 * See LICENSE for license information.
 */

// Package addonsuite runs resource-manager's AddonSuite and Addon controllers and the AddonSuite webhook in-process
// against two kind clusters. The first is both the management cluster, which holds the SaFE CRDs and the suite's
// objects, and a data plane; the second is a data plane only. Charts come from an OCI registry.
//
// The environment it needs is set up by .github/workflows/addonsuite-e2e.yml:
//
//	E2E_CLUSTERS      <cluster>=<kubeconfig context>,... ; the first one is the management cluster. The Addon
//	                  controller dials https://<cluster>, so each name resolves to its apiserver on port 443.
//	E2E_REGISTRY      host:port of a plain-HTTP OCI registry the test pushes its charts to.
//	E2E_WEBHOOK_HOST  address the management cluster's apiserver reaches this process on.
//	E2E_LOG_DIR       optional; the controllers' logs go to a file there instead of stderr.
package addonsuite

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"flag"
	"fmt"
	"io"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"helm.sh/helm/v3/pkg/chart/loader"
	"helm.sh/helm/v3/pkg/chartutil"
	"helm.sh/helm/v3/pkg/registry"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	v1 "github.com/AMD-AIG-AIMA/SAFE/apis/pkg/apis/amd/v1"
	commoncluster "github.com/AMD-AIG-AIMA/SAFE/common/pkg/cluster"
	commonclient "github.com/AMD-AIG-AIMA/SAFE/common/pkg/k8sclient"
	commonutils "github.com/AMD-AIG-AIMA/SAFE/common/pkg/utils"
	"github.com/AMD-AIG-AIMA/SAFE/resource-manager/pkg/resource"
	webhooks "github.com/AMD-AIG-AIMA/SAFE/webhooks/pkg"
)

const (
	webhookPort = 9443
	// webhookConfigName is the ValidatingWebhookConfiguration that sends AddonSuites to the in-process webhook.
	webhookConfigName = "addonsuite-e2e"
	// suiteWebhookPath is where the webhooks module serves AddonSuite validation, as in the primus-safe chart.
	suiteWebhookPath = "/validate-amd-primus-safe-v1-addonsuite"
)

// dataPlane is a kind cluster with the Cluster object that stands for it.
type dataPlane struct {
	name    string
	context string
	config  *rest.Config
}

var (
	scheme = runtime.NewScheme()
	ctx    context.Context
	// mgmt reads and writes the management cluster as the test, not as the controllers.
	mgmt         client.WithWatch
	planes       []*dataPlane
	registryHost string
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(v1.AddToScheme(scheme))
}

func TestMain(m *testing.M) {
	if os.Getenv("E2E_CLUSTERS") == "" {
		fmt.Println("E2E_CLUSTERS is not set; the AddonSuite e2e runs in .github/workflows/addonsuite-e2e.yml")
		os.Exit(0)
	}
	os.Exit(run(m))
}

func run(m *testing.M) int {
	setupLogs()
	defer klog.Flush()
	var cancel context.CancelFunc
	ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	if err := setup(); err != nil {
		fmt.Fprintf(os.Stderr, "setting up the AddonSuite e2e: %v\n", err)
		return 1
	}
	// A webhook left behind would refuse every AddonSuite once this process is gone.
	defer func() {
		_ = mgmt.Delete(context.Background(), &admissionregistrationv1.ValidatingWebhookConfiguration{
			ObjectMeta: metav1.ObjectMeta{Name: webhookConfigName}})
	}()
	return m.Run()
}

func setupLogs() {
	fs := flag.NewFlagSet("klog", flag.ExitOnError)
	klog.InitFlags(fs)
	if dir := os.Getenv("E2E_LOG_DIR"); dir != "" {
		_ = fs.Set("logtostderr", "false")
		_ = fs.Set("alsologtostderr", "false")
		_ = fs.Set("one_output", "true")
		_ = fs.Set("log_file", filepath.Join(dir, "controllers.log"))
	}
	ctrl.SetLogger(klog.NewKlogr())
}

func setup() error {
	registryHost = os.Getenv("E2E_REGISTRY")
	webhookHost := os.Getenv("E2E_WEBHOOK_HOST")
	if registryHost == "" || webhookHost == "" {
		return fmt.Errorf("E2E_REGISTRY and E2E_WEBHOOK_HOST must be set")
	}
	for _, entry := range strings.Split(os.Getenv("E2E_CLUSTERS"), ",") {
		name, kubeContext, ok := strings.Cut(strings.TrimSpace(entry), "=")
		if !ok {
			return fmt.Errorf("E2E_CLUSTERS: %q is not <cluster>=<kubeconfig context>", entry)
		}
		cfg, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(clientcmd.NewDefaultClientConfigLoadingRules(),
			&clientcmd.ConfigOverrides{CurrentContext: kubeContext}).ClientConfig()
		if err != nil {
			return fmt.Errorf("kubeconfig context %s: %w", kubeContext, err)
		}
		cfg.QPS, cfg.Burst = 50, 100
		planes = append(planes, &dataPlane{name: name, context: kubeContext, config: cfg})
	}
	if len(planes) < 2 {
		return fmt.Errorf("E2E_CLUSTERS names %d clusters; the rollout checks need two", len(planes))
	}
	var err error
	if mgmt, err = client.NewWithWatch(planes[0].config, client.Options{Scheme: scheme}); err != nil {
		return err
	}
	if err := pushCharts(); err != nil {
		return err
	}
	for _, p := range planes {
		if err := registerCluster(p); err != nil {
			return err
		}
	}
	return startControllers(webhookHost)
}

// testCharts are the charts the suites install: the chart directory under testdata/charts, and the name and version
// it is pushed under. A version of a service is one chart, so the failing versions are other charts under the
// service's name.
var testCharts = []struct{ dir, name, version string }{
	{"configmap", "a", "0.1.0"},
	{"configmap", "b", "0.1.0"},
	{"configmap", "b", "0.2.0"},
	{"notready", "b", "0.3.0"},
	{"configmap", "c", "0.1.0"},
	{"invalid", "x", "0.1.0"},
	{"configmap", "y", "0.1.0"},
	{"store", "store", "0.1.0"},
}

func pushCharts() error {
	rc, err := registry.NewClient(registry.ClientOptPlainHTTP(), registry.ClientOptWriter(io.Discard))
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "addonsuite-charts")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	for _, c := range testCharts {
		ch, err := loader.LoadDir(filepath.Join("testdata", "charts", c.dir))
		if err != nil {
			return fmt.Errorf("load chart %s: %w", c.dir, err)
		}
		ch.Metadata.Name, ch.Metadata.Version = c.name, c.version
		path, err := chartutil.Save(ch, dir)
		if err != nil {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		ref := strings.TrimPrefix(chartURL(c.name), "oci://") + ":" + c.version
		if _, err := rc.Push(data, ref); err != nil {
			return fmt.Errorf("push %s: %w", ref, err)
		}
	}
	return nil
}

// chartURL is where pushCharts puts the charts of a service.
func chartURL(service string) string {
	return "oci://" + registryHost + "/e2e/" + service
}

// registerCluster leaves a data plane the way ClusterReconciler leaves a ready one: a Cluster object with the
// client certificate and the apiserver endpoint in its status, and a client factory for it, built the same way, in
// resource-manager's object manager, which the suite's readiness probe and the Addon health probe read clusters
// through. The Addon controller builds its own clients from the status.
func registerCluster(p *dataPlane) error {
	cluster := &v1.Cluster{
		ObjectMeta: metav1.ObjectMeta{Name: p.name},
		Spec:       v1.ClusterSpec{ControlPlane: v1.ControlPlane{Nodes: []string{}}},
	}
	if err := mgmt.Create(ctx, cluster); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("create cluster %s: %w", p.name, err)
	}
	if err := mgmt.Get(ctx, client.ObjectKeyFromObject(cluster), cluster); err != nil {
		return err
	}
	cluster.Status.ControlPlaneStatus = v1.ControlPlaneStatus{
		Phase:     v1.ReadyPhase,
		CertData:  base64.StdEncoding.EncodeToString(p.config.CertData),
		KeyData:   base64.StdEncoding.EncodeToString(p.config.KeyData),
		CAData:    base64.StdEncoding.EncodeToString(p.config.CAData),
		Endpoints: []string{p.config.Host},
	}
	if err := mgmt.Status().Update(ctx, cluster); err != nil {
		return fmt.Errorf("set the status of cluster %s: %w", p.name, err)
	}
	factory, err := commoncluster.NewClientFactoryForCluster(ctx, mgmt, cluster, commonclient.DisableInformer)
	if err != nil {
		return fmt.Errorf("client factory of cluster %s: %w", p.name, err)
	}
	commonutils.NewObjectManagerSingleton().AddOrReplace(p.name, factory)
	return nil
}

// startControllers runs the Addon and AddonSuite controllers and the AddonSuite webhook against the management
// cluster, with kind's admin credentials, and registers the webhook with its apiserver.
func startControllers(webhookHost string) error {
	certDir, err := os.MkdirTemp("", "addonsuite-webhook")
	if err != nil {
		return err
	}
	caPEM, err := writeServingCert(certDir, webhookHost)
	if err != nil {
		return err
	}
	mgr, err := ctrl.NewManager(planes[0].config, ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
		WebhookServer:          webhook.NewServer(webhook.Options{Port: webhookPort, CertDir: certDir}),
	})
	if err != nil {
		return err
	}
	if err := resource.SetupAddonController(mgr); err != nil {
		return fmt.Errorf("addon controller: %w", err)
	}
	if err := resource.SetupAddonSuiteController(mgr); err != nil {
		return fmt.Errorf("addon suite controller: %w", err)
	}
	server := mgr.GetWebhookServer()
	webhooks.AddAddonSuiteWebhook(mgr, &server, admission.NewDecoder(scheme))
	go func() {
		if err := mgr.Start(ctx); err != nil {
			klog.Errorf("[e2e] the manager stopped: %v", err)
		}
	}()
	deadline := time.Now().Add(time.Minute)
	for server.StartedChecker()(nil) != nil {
		if time.Now().After(deadline) {
			return fmt.Errorf("the webhook server did not start: %w", server.StartedChecker()(nil))
		}
		time.Sleep(time.Second)
	}
	return registerWebhook(webhookHost, caPEM)
}

func registerWebhook(host string, caPEM []byte) error {
	url := "https://" + net.JoinHostPort(host, strconv.Itoa(webhookPort)) + suiteWebhookPath
	fail, none := admissionregistrationv1.Fail, admissionregistrationv1.SideEffectClassNone
	config := &admissionregistrationv1.ValidatingWebhookConfiguration{
		ObjectMeta: metav1.ObjectMeta{Name: webhookConfigName},
		Webhooks: []admissionregistrationv1.ValidatingWebhook{{
			Name:         "vaddonsuite.kb.io",
			ClientConfig: admissionregistrationv1.WebhookClientConfig{URL: &url, CABundle: caPEM},
			Rules: []admissionregistrationv1.RuleWithOperations{{
				Operations: []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update},
				Rule: admissionregistrationv1.Rule{
					APIGroups: []string{v1.SchemeGroupVersion.Group}, APIVersions: []string{v1.SchemeGroupVersion.Version},
					Resources: []string{"addonsuites"},
				},
			}},
			FailurePolicy:           &fail,
			SideEffects:             &none,
			AdmissionReviewVersions: []string{"v1"},
		}},
	}
	if err := mgmt.Delete(ctx, config.DeepCopy()); client.IgnoreNotFound(err) != nil {
		return err
	}
	return mgmt.Create(ctx, config)
}

// writeServingCert writes a certificate for host, signed by a new CA, as the webhook server's tls.crt and tls.key,
// and returns the CA.
func writeServingCert(dir, host string) ([]byte, error) {
	now := time.Now()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	ca := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "addonsuite-e2e-ca"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(24 * time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, &caKey.PublicKey, caKey)
	if err != nil {
		return nil, err
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	leaf := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "addonsuite-e2e-webhook"},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	if ip := net.ParseIP(host); ip != nil {
		leaf.IPAddresses = []net.IP{ip}
	} else {
		leaf.DNSNames = []string{host}
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leaf, ca, &key.PublicKey, caKey)
	if err != nil {
		return nil, err
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(dir, "tls.crt"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER}), 0o600); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(dir, "tls.key"), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		return nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), nil
}
