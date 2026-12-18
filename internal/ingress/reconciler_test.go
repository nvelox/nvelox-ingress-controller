package ingress

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"os/signal"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"

	"github.com/nvelox/nvelox-ingress-controller/internal/reloader"
	"github.com/nvelox/nvelox-ingress-controller/internal/translator"
)

const (
	testClass   = "nvelox"
	testSvcNS   = "nvelox-ingress"
	testSvcName = "nvelox-ingress-controller"
)

// writeCounter counts every write the reconciler sends to the apiserver.
type writeCounter struct {
	mu     sync.Mutex
	status int // status subresource patches/updates
	other  int // any other create/update/patch/delete
}

func (w *writeCounter) get() (status, other int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.status, w.other
}

// newTestClient builds a fake client that behaves like the informer-cache
// client in production in the one way that matters here: every Node List
// returns the Nodes in a different order (the cache iterates a Go map). The
// rotation is deterministic so a test that depends on it never flakes.
func newTestClient(t *testing.T, w *writeCounter, objs ...client.Object) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	var nodeLists int
	countOther := func() { w.mu.Lock(); w.other++; w.mu.Unlock() }
	return fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(objs...).
		WithStatusSubresource(&networkingv1.Ingress{}).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if err := c.List(ctx, list, opts...); err != nil {
					return err
				}
				nodes, ok := list.(*corev1.NodeList)
				if !ok || len(nodes.Items) == 0 {
					return nil
				}
				slices.SortFunc(nodes.Items, func(a, b corev1.Node) int { return strings.Compare(a.Name, b.Name) })
				nodeLists++
				k := nodeLists % len(nodes.Items)
				nodes.Items = append(nodes.Items[k:], nodes.Items[:k]...)
				return nil
			},
			SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				w.mu.Lock()
				w.status++
				w.mu.Unlock()
				return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
			},
			SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				w.mu.Lock()
				w.status++
				w.mu.Unlock()
				return c.SubResource(sub).Update(ctx, obj, opts...)
			},
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				countOther()
				return c.Create(ctx, obj, opts...)
			},
			Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
				countOther()
				return c.Update(ctx, obj, opts...)
			},
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				countOther()
				return c.Patch(ctx, obj, patch, opts...)
			},
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				countOther()
				return c.Delete(ctx, obj, opts...)
			},
		}).
		Build()
}

// testReloader returns a Reloader that succeeds without a real nvelox.
// Reconcile renders + reloads BEFORE it publishes status, so the reload
// has to work for the status path to run at all. The pid file points at
// this test process and SIGHUP is captured for the test's lifetime, so the
// reload signal is harmless.
func testReloader(t *testing.T) *reloader.Reloader {
	t.Helper()
	sig := make(chan os.Signal, 16)
	signal.Notify(sig, syscall.SIGHUP)
	t.Cleanup(func() { signal.Stop(sig) })
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "nvelox.pid")
	if err := os.WriteFile(pidFile, []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
		t.Fatal(err)
	}
	return &reloader.Reloader{ConfigPath: filepath.Join(dir, "k8s.yaml"), PIDFile: pidFile}
}

func testNode(name, ip string) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Status: corev1.NodeStatus{Addresses: []corev1.NodeAddress{
			{Type: corev1.NodeHostName, Address: name},
			{Type: corev1.NodeInternalIP, Address: ip},
		}},
	}
}

func testIngress(ns, name string, lbIPs ...string) *networkingv1.Ingress {
	class := testClass
	ing := &networkingv1.Ingress{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
		Spec:       networkingv1.IngressSpec{IngressClassName: &class},
	}
	for _, ip := range lbIPs {
		ing.Status.LoadBalancer.Ingress = append(ing.Status.LoadBalancer.Ingress,
			networkingv1.IngressLoadBalancerIngress{IP: ip})
	}
	return ing
}

func testNodePortService() *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: testSvcNS, Name: testSvcName},
		Spec: corev1.ServiceSpec{
			Type:  corev1.ServiceTypeNodePort,
			Ports: []corev1.ServicePort{{Name: "http", Port: 80}},
		},
	}
}

func testReconciler(t *testing.T, c client.Client) *Reconciler {
	t.Helper()
	return &Reconciler{
		Client:         c,
		IngressClass:   testClass,
		HTTPPort:       8080,
		HTTPSPort:      8443,
		Reload:         testReloader(t),
		PublishService: testSvcNS + "/" + testSvcName,
	}
}

func lbIPs(t *testing.T, c client.Client, ns, name string) []string {
	t.Helper()
	var ing networkingv1.Ingress
	if err := c.Get(context.Background(), client.ObjectKey{Namespace: ns, Name: name}, &ing); err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range ing.Status.LoadBalancer.Ingress {
		out = append(out, e.IP)
	}
	return out
}

// TestReconcileUnchangedStatusIssuesNoWrites is the regression test for the
// status PATCH loop seen in production (~6 PATCH/s for 10 Ingresses): the
// Node List order changed on every reconcile, the order-sensitive status
// comparison treated each new order as a change, and every reconcile patched
// every Ingress. With the address set unchanged, no write may be sent.
func TestReconcileUnchangedStatusIssuesNoWrites(t *testing.T) {
	w := &writeCounter{}
	c := newTestClient(t, w,
		testNodePortService(),
		testNode("node-1", "10.0.0.101"),
		testNode("node-2", "10.0.0.102"),
		testNode("node-3", "10.0.0.103"),
		// Already-published status, in sorted order and in an older
		// writer's rotated order: both hold the same address set.
		testIngress("app", "sorted", "10.0.0.101", "10.0.0.102", "10.0.0.103"),
		testIngress("app", "rotated", "10.0.0.103", "10.0.0.101", "10.0.0.102"),
	)
	r := testReconciler(t, c)

	// Several reconciles, each seeing the Nodes in a different order.
	for i := 0; i < 6; i++ {
		if _, err := r.Reconcile(context.Background(), ctrl.Request{}); err != nil {
			t.Fatalf("reconcile %d: %v", i, err)
		}
	}
	if status, other := w.get(); status != 0 || other != 0 {
		t.Fatalf("unchanged status: got %d status writes and %d other writes, want 0 and 0", status, other)
	}
}

// TestReconcileChangedAddressesWritesOnceSorted checks the other direction:
// a real address change is published exactly once per Ingress, in sorted
// order, and later reconciles with a different Node order send nothing.
func TestReconcileChangedAddressesWritesOnceSorted(t *testing.T) {
	notOurs := testIngress("other", "not-ours")
	foreignClass := "other-class"
	notOurs.Spec.IngressClassName = &foreignClass

	w := &writeCounter{}
	c := newTestClient(t, w,
		testNodePortService(),
		testNode("node-1", "10.0.0.101"),
		testNode("node-2", "10.0.0.102"),
		testNode("node-3", "10.0.0.103"),
		testIngress("app", "a", "10.0.0.101", "10.0.0.102"), // node-3 is new
		testIngress("app", "b"),                             // never published
		notOurs,                                             // another class: never touched
	)
	r := testReconciler(t, c)
	if _, err := r.Reconcile(context.Background(), ctrl.Request{}); err != nil {
		t.Fatal(err)
	}
	if status, _ := w.get(); status != 2 {
		t.Fatalf("first reconcile: got %d status writes, want 2 (one per owned Ingress)", status)
	}
	want := []string{"10.0.0.101", "10.0.0.102", "10.0.0.103"}
	for _, name := range []string{"a", "b"} {
		if got := lbIPs(t, c, "app", name); !slices.Equal(got, want) {
			t.Errorf("app/%s status = %v, want %v", name, got, want)
		}
	}
	if got := lbIPs(t, c, "other", "not-ours"); len(got) != 0 {
		t.Errorf("foreign-class Ingress got status %v, want none", got)
	}

	for i := 0; i < 5; i++ {
		if _, err := r.Reconcile(context.Background(), ctrl.Request{}); err != nil {
			t.Fatalf("reconcile %d: %v", i, err)
		}
	}
	if status, other := w.get(); status != 2 || other != 0 {
		t.Fatalf("after convergence: got %d status and %d other writes in total, want 2 and 0", status, other)
	}
}

func TestIngressStatusEqualIgnoresOrder(t *testing.T) {
	lb := func(entries ...string) []networkingv1.IngressLoadBalancerIngress {
		var out []networkingv1.IngressLoadBalancerIngress
		for _, e := range entries {
			ip, host, _ := strings.Cut(e, "|")
			out = append(out, networkingv1.IngressLoadBalancerIngress{IP: ip, Hostname: host})
		}
		return out
	}
	cases := []struct {
		name string
		a, b []networkingv1.IngressLoadBalancerIngress
		want bool
	}{
		{"both empty", nil, nil, true},
		{"same order", lb("1.1.1.1", "2.2.2.2"), lb("1.1.1.1", "2.2.2.2"), true},
		{"rotated", lb("1.1.1.1", "2.2.2.2", "3.3.3.3"), lb("3.3.3.3", "1.1.1.1", "2.2.2.2"), true},
		{"hostnames reordered", lb("|a.example", "|b.example"), lb("|b.example", "|a.example"), true},
		{"different length", lb("1.1.1.1"), lb("1.1.1.1", "2.2.2.2"), false},
		{"different IP", lb("1.1.1.1", "2.2.2.2"), lb("1.1.1.1", "2.2.2.3"), false},
		{"different hostname", lb("1.1.1.1|a.example"), lb("1.1.1.1|b.example"), false},
		{"duplicate vs distinct", lb("1.1.1.1", "1.1.1.1"), lb("1.1.1.1", "2.2.2.2"), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a, b := slices.Clone(tc.a), slices.Clone(tc.b)
			if got := ingressStatusEqual(tc.a, tc.b); got != tc.want {
				t.Fatalf("ingressStatusEqual = %v, want %v", got, tc.want)
			}
			if !reflect.DeepEqual(a, tc.a) || !reflect.DeepEqual(b, tc.b) {
				t.Fatal("ingressStatusEqual reordered its inputs")
			}
		})
	}
}

func TestIngressEventFilter(t *testing.T) {
	p := IngressEventFilter()
	base := testIngress("app", "a")
	base.Generation = 3
	base.Annotations = map[string]string{"nvelox.io/rate-limit": "10"}

	statusOnly := base.DeepCopy()
	statusOnly.ResourceVersion = "2"
	statusOnly.Status.LoadBalancer.Ingress = []networkingv1.IngressLoadBalancerIngress{{IP: "10.0.0.101"}}

	specChanged := base.DeepCopy()
	specChanged.Generation = 4

	annotationChanged := base.DeepCopy()
	annotationChanged.Annotations = map[string]string{"nvelox.io/rate-limit": "20"}

	if p.Update(event.UpdateEvent{ObjectOld: base, ObjectNew: statusOnly}) {
		t.Error("status-only update passed the filter; it would re-trigger reconcile")
	}
	if !p.Update(event.UpdateEvent{ObjectOld: base, ObjectNew: specChanged}) {
		t.Error("spec (generation) change was filtered out")
	}
	if !p.Update(event.UpdateEvent{ObjectOld: base, ObjectNew: annotationChanged}) {
		t.Error("annotation change was filtered out")
	}
	if !p.Create(event.CreateEvent{Object: base}) {
		t.Error("create was filtered out")
	}
	if !p.Delete(event.DeleteEvent{Object: base}) {
		t.Error("delete was filtered out")
	}
}

// --- Regression tests for SEC-IC-1, SEC-IC-3, PERF-IC-1..3, BUG-IC-1..2 ---

func genSelfSignedPEM(t *testing.T, cn string) (certPEM, keyPEM []byte) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: cn},
		DNSNames:     []string{cn},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("CreateCertificate: %v", err)
	}
	keyDER, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		t.Fatalf("MarshalECPrivateKey: %v", err)
	}
	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	return certPEM, keyPEM
}

func tlsIngress(ns, name, host, svc string, port int32, secret string) *networkingv1.Ingress {
	ing := testIngress(ns, name)
	pt := networkingv1.PathTypePrefix
	ing.Spec.Rules = []networkingv1.IngressRule{{
		Host: host,
		IngressRuleValue: networkingv1.IngressRuleValue{HTTP: &networkingv1.HTTPIngressRuleValue{
			Paths: []networkingv1.HTTPIngressPath{{
				Path:     "/",
				PathType: &pt,
				Backend: networkingv1.IngressBackend{
					Service: &networkingv1.IngressServiceBackend{
						Name: svc,
						Port: networkingv1.ServiceBackendPort{Number: port},
					},
				},
			}},
		}},
	}}
	if secret != "" {
		ing.Spec.TLS = []networkingv1.IngressTLS{{Hosts: []string{host}, SecretName: secret}}
	}
	return ing
}

// SEC-IC-1 + SEC-IC-3: Hyphenated namespace/secret pairs write distinct files
// via TLSFileBase, invalid/missing Secrets are excluded from ValidTLSSecrets
// (so valid HTTPS hosts keep rendering), and stale TLS files are pruned.
func TestSEC_IC_1_And_3_TLSSyncIsolationAndValidation(t *testing.T) {
	crt1, key1 := genSelfSignedPEM(t, "one.example.test")
	crt2, key2 := genSelfSignedPEM(t, "two.example.test")

	sec1 := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "a-b", Name: "c"},
		Type:       corev1.SecretTypeTLS,
		Data:       map[string][]byte{corev1.TLSCertKey: crt1, corev1.TLSPrivateKeyKey: key1},
	}
	sec2 := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "a", Name: "b-c"},
		Type:       corev1.SecretTypeTLS,
		Data:       map[string][]byte{corev1.TLSCertKey: crt2, corev1.TLSPrivateKeyKey: key2},
	}
	// Mismatched cert/key pair: cert from crt1, key from key2.
	secBad := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "prod", Name: "corrupt-tls"},
		Type:       corev1.SecretTypeTLS,
		Data:       map[string][]byte{corev1.TLSCertKey: crt1, corev1.TLSPrivateKeyKey: key2},
	}

	ing1 := tlsIngress("a-b", "ing", "one.example.test", "c", 80, "c")
	ing2 := tlsIngress("a", "ing", "two.example.test", "b-c", 80, "b-c")
	ingBad := tlsIngress("prod", "corrupt", "bad.example.test", "web", 80, "corrupt-tls")
	ingMissing := tlsIngress("prod", "missing", "missing.example.test", "web", 80, "does-not-exist")

	w := &writeCounter{}
	c := newTestClient(t, w, sec1, sec2, secBad, ing1, ing2, ingBad, ingMissing)
	r := testReconciler(t, c)
	r.PublishService = ""
	r.WatchTLSSecrets = true
	r.TLSCertDir = t.TempDir()

	// Seed a stale cert file to verify pruneStaleTLS removes it.
	stalePath := filepath.Join(r.TLSCertDir, "old-orphaned.crt")
	if err := os.WriteFile(stalePath, []byte("stale"), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := r.Reconcile(context.Background(), ctrl.Request{}); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}

	// Both hyphen-colliding secrets exist independently on disk with their exact bytes.
	got1, err := os.ReadFile(filepath.Join(r.TLSCertDir, translator.TLSFileBase("a-b", "c")+".crt"))
	if err != nil || !bytes.Equal(got1, crt1) {
		t.Fatalf("a-b/c cert mismatch: err=%v", err)
	}
	got2, err := os.ReadFile(filepath.Join(r.TLSCertDir, translator.TLSFileBase("a", "b-c")+".crt"))
	if err != nil || !bytes.Equal(got2, crt2) {
		t.Fatalf("a/b-c cert mismatch: err=%v", err)
	}
	// Corrupt secret must NOT have been written to disk.
	if _, err := os.Stat(filepath.Join(r.TLSCertDir, translator.TLSFileBase("prod", "corrupt-tls")+".crt")); !os.IsNotExist(err) {
		t.Errorf("corrupt TLS secret should not be written to disk")
	}
	// Stale file must be pruned.
	if _, err := os.Stat(stalePath); !os.IsNotExist(err) {
		t.Errorf("stale cert %s was not pruned", stalePath)
	}

	cfgBytes, err := os.ReadFile(r.Reload.ConfigPath)
	if err != nil {
		t.Fatalf("read rendered config: %v", err)
	}
	cfg := string(cfgBytes)
	for _, want := range []string{
		"one.example.test",
		"two.example.test",
		translator.TLSFileBase("a-b", "c") + ".crt",
		translator.TLSFileBase("a", "b-c") + ".crt",
	} {
		if !strings.Contains(cfg, want) {
			t.Errorf("missing %q in rendered config:\n%s", want, cfg)
		}
	}
	for _, forbid := range []string{"bad.example.test", "missing.example.test", "corrupt-tls", "does-not-exist"} {
		if strings.Contains(cfg, forbid) {
			t.Errorf("invalid/missing TLS secret leaked %q into rendered config:\n%s", forbid, cfg)
		}
	}
}

// PERF-IC-1: writeTLSFiles skips atomicWrite/fsync when existing file bytes
// match, doing 0 disk writes on steady-state reconciles, and rewrites when
// rotated.
func TestPERF_IC_1_WriteTLSFilesSkipsUnchangedWrites(t *testing.T) {
	crt1, key1 := genSelfSignedPEM(t, "rot.example.test")
	crt2, key2 := genSelfSignedPEM(t, "rot.example.test")

	sec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "rot-tls"},
		Type:       corev1.SecretTypeTLS,
		Data:       map[string][]byte{corev1.TLSCertKey: crt1, corev1.TLSPrivateKeyKey: key1},
	}
	dir := t.TempDir()
	if err := writeTLSFiles(dir, "default", "rot-tls", sec); err != nil {
		t.Fatalf("first writeTLSFiles: %v", err)
	}

	crtPath := filepath.Join(dir, translator.TLSFileBase("default", "rot-tls")+".crt")
	keyPath := filepath.Join(dir, translator.TLSFileBase("default", "rot-tls")+".key")

	// Stamp an old mtime so any rewrite is guaranteed to change both mtime and inode.
	past := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, p := range []string{crtPath, keyPath} {
		if err := os.Chtimes(p, past, past); err != nil {
			t.Fatal(err)
		}
	}
	crtStat1, err := os.Stat(crtPath)
	if err != nil {
		t.Fatal(err)
	}
	keyStat1, err := os.Stat(keyPath)
	if err != nil {
		t.Fatal(err)
	}

	// Second call with identical Secret bytes must perform 0 writes.
	if err := writeTLSFiles(dir, "default", "rot-tls", sec); err != nil {
		t.Fatalf("second writeTLSFiles: %v", err)
	}
	crtStat2, err := os.Stat(crtPath)
	if err != nil {
		t.Fatal(err)
	}
	keyStat2, err := os.Stat(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	if !crtStat2.ModTime().Equal(crtStat1.ModTime()) || !os.SameFile(crtStat1, crtStat2) {
		t.Errorf("unchanged cert file was rewritten")
	}
	if !keyStat2.ModTime().Equal(keyStat1.ModTime()) || !os.SameFile(keyStat1, keyStat2) {
		t.Errorf("unchanged key file was rewritten")
	}

	// Rotated cert/key MUST be rewritten.
	sec.Data[corev1.TLSCertKey] = crt2
	sec.Data[corev1.TLSPrivateKeyKey] = key2
	if err := writeTLSFiles(dir, "default", "rot-tls", sec); err != nil {
		t.Fatalf("rotated writeTLSFiles: %v", err)
	}
	gotCrt, err := os.ReadFile(crtPath)
	if err != nil || !bytes.Equal(gotCrt, crt2) {
		t.Fatalf("rotated cert not written: err=%v", err)
	}
}

// PERF-IC-2 + BUG-IC-2: buildEndpointAddressMap resolves ServicePort.Name ->
// EndpointSlice.Ports[].Name (port != targetPort), skips Terminating & NotReady
// endpoints, formats IPv6 via net.JoinHostPort, and sorts + compacts output.
func TestPERF_IC_2_And_BUG_IC_2_EndpointAddressMapping(t *testing.T) {
	readyTrue := true
	readyFalse := false
	termTrue := true
	termFalse := false
	tcp := corev1.ProtocolTCP
	udp := corev1.ProtocolUDP
	httpName := "http"
	udpName := "metrics"
	emptyName := ""
	podPort := int32(8080)
	udpPort := int32(9100)
	singlePodPort := int32(9090)

	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: "app", Name: "web"},
		Spec: corev1.ServiceSpec{
			Ports: []corev1.ServicePort{
				{Name: "metrics", Protocol: udp, Port: 80, TargetPort: intstr.FromInt(9100)},
				{Name: "http", Protocol: tcp, Port: 80, TargetPort: intstr.FromInt(8080)},
			},
		},
	}
	singleSvc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Namespace: "app", Name: "unnamed"},
		Spec: corev1.ServiceSpec{
			Ports: []corev1.ServicePort{
				{Port: 9000, TargetPort: intstr.FromInt(9090)},
			},
		},
	}

	slice1 := &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "app",
			Name:      "web-slice-1",
			Labels:    map[string]string{discoveryv1.LabelServiceName: "web"},
		},
		AddressType: discoveryv1.AddressTypeIPv4,
		Ports: []discoveryv1.EndpointPort{
			{Name: &udpName, Protocol: &udp, Port: &udpPort},
			{Name: &httpName, Protocol: &tcp, Port: &podPort},
		},
		Endpoints: []discoveryv1.Endpoint{
			{Addresses: []string{"10.1.0.9", "10.1.0.2"}, Conditions: discoveryv1.EndpointConditions{Ready: &readyTrue, Terminating: &termFalse}},
			{Addresses: []string{"10.1.0.50"}, Conditions: discoveryv1.EndpointConditions{Ready: &readyFalse}},
			{Addresses: []string{"10.1.0.60"}, Conditions: discoveryv1.EndpointConditions{Ready: &readyTrue, Terminating: &termTrue}},
			{Addresses: []string{"10.1.0.61"}, Conditions: discoveryv1.EndpointConditions{Terminating: &termTrue}},
		},
	}
	slice2 := &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "app",
			Name:      "web-slice-2",
			Labels:    map[string]string{discoveryv1.LabelServiceName: "web"},
		},
		AddressType: discoveryv1.AddressTypeIPv6,
		Ports: []discoveryv1.EndpointPort{
			{Name: &httpName, Protocol: &tcp, Port: &podPort},
		},
		Endpoints: []discoveryv1.Endpoint{
			{Addresses: []string{"2001:db8::2", "10.1.0.2", "2001:db8::1"}, Conditions: discoveryv1.EndpointConditions{Ready: &readyTrue}},
		},
	}
	singleSlice := &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "app",
			Name:      "unnamed-slice-1",
			Labels:    map[string]string{discoveryv1.LabelServiceName: "unnamed"},
		},
		AddressType: discoveryv1.AddressTypeIPv4,
		Ports: []discoveryv1.EndpointPort{
			{Name: &emptyName, Protocol: &tcp, Port: &singlePodPort},
		},
		Endpoints: []discoveryv1.Endpoint{
			{Addresses: []string{"10.2.0.5"}, Conditions: discoveryv1.EndpointConditions{Ready: &readyTrue}},
		},
	}

	ing := tlsIngress("app", "web", "web.example.test", "web", 80, "")
	pt := networkingv1.PathTypePrefix
	ing.Spec.Rules[0].HTTP.Paths = append(ing.Spec.Rules[0].HTTP.Paths, networkingv1.HTTPIngressPath{
		Path:     "/single",
		PathType: &pt,
		Backend: networkingv1.IngressBackend{
			Service: &networkingv1.IngressServiceBackend{
				Name: "unnamed",
				Port: networkingv1.ServiceBackendPort{Number: 9000},
			},
		},
	})

	w := &writeCounter{}
	c := newTestClient(t, w, svc, singleSvc, slice1, slice2, singleSlice, ing)
	r := testReconciler(t, c)
	r.PublishService = ""

	addrs, err := r.buildEndpointAddressMap(context.Background(), []networkingv1.Ingress{*ing}, nil)
	if err != nil {
		t.Fatalf("buildEndpointAddressMap: %v", err)
	}
	wantWeb := []string{"10.1.0.2:8080", "10.1.0.9:8080", "[2001:db8::1]:8080", "[2001:db8::2]:8080"}
	if !slices.Equal(addrs["app/web/80"], wantWeb) {
		t.Errorf("app/web/80 = %v, want %v", addrs["app/web/80"], wantWeb)
	}
	wantUnnamed := []string{"10.2.0.5:9090"}
	if !slices.Equal(addrs["app/unnamed/9000"], wantUnnamed) {
		t.Errorf("app/unnamed/9000 = %v, want %v", addrs["app/unnamed/9000"], wantUnnamed)
	}
}

// PERF-IC-3: TLSSecretEventFilter passes only kubernetes.io/tls Secrets.
func TestPERF_IC_3_TLSSecretEventFilter(t *testing.T) {
	p := TLSSecretEventFilter()
	tlsSec := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "app", Name: "tls"}, Type: corev1.SecretTypeTLS}
	opaqueSec := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "app", Name: "cfg"}, Type: corev1.SecretTypeOpaque}
	helmSec := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "app", Name: "sh.helm.release.v1.x"}, Type: "helm.sh/release.v1"}

	if !p.Create(event.CreateEvent{Object: tlsSec}) {
		t.Error("kubernetes.io/tls Create should pass")
	}
	if !p.Update(event.UpdateEvent{ObjectOld: tlsSec, ObjectNew: tlsSec}) {
		t.Error("kubernetes.io/tls Update should pass")
	}
	if !p.Delete(event.DeleteEvent{Object: tlsSec}) {
		t.Error("kubernetes.io/tls Delete should pass")
	}
	for _, nonTLS := range []*corev1.Secret{opaqueSec, helmSec} {
		if p.Create(event.CreateEvent{Object: nonTLS}) {
			t.Errorf("non-TLS Create (%s) should be dropped", nonTLS.Type)
		}
		if p.Update(event.UpdateEvent{ObjectOld: nonTLS, ObjectNew: nonTLS}) {
			t.Errorf("non-TLS Update (%s) should be dropped", nonTLS.Type)
		}
		if p.Delete(event.DeleteEvent{Object: nonTLS}) {
			t.Errorf("non-TLS Delete (%s) should be dropped", nonTLS.Type)
		}
	}
}

// BUG-IC-1: When WatchTLSSecrets is false, an Ingress declaring spec.tls[] and
// redirect-https=true still renders on plain HTTP :8080 with zero HTTPS
// listeners or 301 redirects, and concurrent Reconcile calls remain race-free.
func TestBUG_IC_1_WatchTLSSecretsOffEmitsPlainHTTP_RaceSafe(t *testing.T) {
	ing := tlsIngress("app", "edge-tls", "edge.example.test", "web", 80, "edge-secret")
	ing.Annotations = map[string]string{"nvelox.io/redirect-https": "true"}

	w := &writeCounter{}
	c := newTestClient(t, w, ing)
	r := testReconciler(t, c)
	r.PublishService = ""
	r.WatchTLSSecrets = false
	r.TLSCertDir = t.TempDir()

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := r.Reconcile(context.Background(), ctrl.Request{}); err != nil {
				t.Errorf("Reconcile: %v", err)
			}
			_ = r.Ready()
		}()
	}
	wg.Wait()

	cfgBytes, err := os.ReadFile(r.Reload.ConfigPath)
	if err != nil {
		t.Fatalf("read config: %v", err)
	}
	cfg := string(cfgBytes)
	if !strings.Contains(cfg, "edge.example.test") || !strings.Contains(cfg, "protocol: http") {
		t.Errorf("expected plain HTTP route for edge.example.test:\n%s", cfg)
	}
	if strings.Contains(cfg, "protocol: https") || strings.Contains(cfg, "redirect:") {
		t.Errorf("WatchTLSSecrets=false must emit zero HTTPS listeners or redirects:\n%s", cfg)
	}
}
