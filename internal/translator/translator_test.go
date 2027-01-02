// Translator tests — golden-output for the Ingress→nvelox-YAML
// mapping. Goal: every change that touches Render() has to face a
// diff against these expectations, so renaming a field or reordering
// a stable-sort key shows up as a test failure rather than a quiet
// production regression.
//
// Fixtures are constructed inline (typed Ingress objects) rather
// than loaded from disk — keeps the test self-contained and lets
// you Cmd-click straight from a failure to the input that produced
// it. Expected output is a raw string literal: when it deliberately
// changes, the diff in PR review is the actual YAML change.
package translator

import (
	"regexp"
	"strings"
	"testing"
	"time"

	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"sigs.k8s.io/yaml"
)

// ingress builds the smallest valid Ingress fixture inline. tlsSecrets
// optional — pass {"host": "secret-name"} to add spec.tls entries.
func ingress(ns, name string, rules []networkingv1.IngressRule, tlsSecrets map[string]string) networkingv1.Ingress {
	ing := networkingv1.Ingress{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
		Spec:       networkingv1.IngressSpec{Rules: rules},
	}
	// Group hosts by secret so we emit one tls[] entry per secret —
	// closer to how real users author Ingresses.
	bySecret := map[string][]string{}
	for host, secret := range tlsSecrets {
		bySecret[secret] = append(bySecret[secret], host)
	}
	for secret, hosts := range bySecret {
		ing.Spec.TLS = append(ing.Spec.TLS, networkingv1.IngressTLS{
			Hosts:      hosts,
			SecretName: secret,
		})
	}
	return ing
}

// rule builds a single host rule with one or more (path, service, port) tuples.
func rule(host string, paths ...pathSpec) networkingv1.IngressRule {
	prefix := networkingv1.PathTypePrefix
	r := networkingv1.IngressRule{Host: host}
	r.HTTP = &networkingv1.HTTPIngressRuleValue{}
	for _, p := range paths {
		r.HTTP.Paths = append(r.HTTP.Paths, networkingv1.HTTPIngressPath{
			Path:     p.path,
			PathType: &prefix,
			Backend: networkingv1.IngressBackend{
				Service: &networkingv1.IngressServiceBackend{
					Name: p.service,
					Port: networkingv1.ServiceBackendPort{Number: int32(p.port)},
				},
			},
		})
	}
	return r
}

type pathSpec struct {
	path    string
	service string
	port    int
}

func TestRender_EmptyCluster_NoDefaultBackend(t *testing.T) {
	// No Ingresses, no default backend → empty config. nvelox
	// include glob picks up an empty file, binds nothing, port stays
	// closed. This is the "smaller surface" posture some operators
	// prefer.
	got, err := Render(Inputs{HTTPPort: 8080, HTTPSPort: 8443})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	want := "{}\n"
	if string(got) != want {
		t.Errorf("mismatch\n--- want ---\n%s\n--- got ---\n%s", want, string(got))
	}
}

func TestRender_EmptyCluster_WithDefaultBackend(t *testing.T) {
	// No Ingresses, default backend enabled → catch-all 404 listener.
	// Critical regression test: this is what makes the in-pod port
	// bind on a fresh cluster.
	got, err := Render(Inputs{
		HTTPPort:           8080,
		HTTPSPort:          8443,
		DefaultBackendRoot: "/etc/nvelox/default-www",
	})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	want := `listeners:
- bind: :8080
  name: k8s-http
  protocol: http
  routes:
  - match:
      path_prefix: /
    static:
      root: /etc/nvelox/default-www
    try_files:
      fallback: =404
      files:
      - $uri
`
	if string(got) != want {
		t.Errorf("mismatch\n--- want ---\n%s\n--- got ---\n%s", want, string(got))
	}
}

func TestRender_SingleHostHTTP(t *testing.T) {
	in := Inputs{
		HTTPPort:  8080,
		HTTPSPort: 8443,
		Ingresses: []networkingv1.Ingress{
			ingress("default", "echo",
				[]networkingv1.IngressRule{
					rule("echo.example.com", pathSpec{"/", "echo", 5678}),
				}, nil),
		},
	}
	got, err := Render(in)
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	bName := backendName("default", "echo", 5678)
	want := `backends:
- name: ` + bName + `
  servers:
  - echo.default.svc.cluster.local:5678
listeners:
- bind: :8080
  name: k8s-http
  protocol: http
  routes:
  - backend: ` + bName + `
    match:
      host: echo.example.com
      path_prefix: /
`
	if string(got) != want {
		t.Errorf("mismatch\n--- want ---\n%s\n--- got ---\n%s", want, string(got))
	}
}

func TestRender_DefaultBackendAppendedLast(t *testing.T) {
	// Real route + default backend → user route FIRST, catch-all
	// LAST. first-match-wins means the catch-all only fires for
	// unmatched requests, which is the whole point of having one.
	in := Inputs{
		HTTPPort:           8080,
		HTTPSPort:          8443,
		DefaultBackendRoot: "/etc/nvelox/default-www",
		Ingresses: []networkingv1.Ingress{
			ingress("default", "echo",
				[]networkingv1.IngressRule{
					rule("echo.example.com", pathSpec{"/", "echo", 5678}),
				}, nil),
		},
	}
	got, err := Render(in)
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	// Both routes share the SAME listener (single :8080 bind).
	// User route must appear at index 0; catch-all at index 1.
	s := string(got)
	userIdx := strings.Index(s, "backend: "+backendName("default", "echo", 5678))
	catchIdx := strings.Index(s, "/etc/nvelox/default-www")
	if userIdx < 0 || catchIdx < 0 {
		t.Fatalf("missing route in render:\n%s", s)
	}
	if userIdx > catchIdx {
		t.Errorf("catch-all route ordered BEFORE user route — would shadow real Ingresses\n%s", s)
	}
}

func TestRender_PathFanout(t *testing.T) {
	// One host, two paths, two backends. nvelox is first-match-wins;
	// translator preserves the order from the Ingress spec, so the
	// user is responsible for ordering /api before /.
	in := Inputs{
		HTTPPort:  8080,
		HTTPSPort: 8443,
		Ingresses: []networkingv1.Ingress{
			ingress("default", "shop",
				[]networkingv1.IngressRule{
					rule("shop.example.com",
						pathSpec{"/api", "api", 80},
						pathSpec{"/", "frontend", 80},
					),
				}, nil),
		},
	}
	got, err := Render(in)
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	s := string(got)
	apiIdx := strings.Index(s, "backend: "+backendName("default", "api", 80))
	frontIdx := strings.Index(s, "backend: "+backendName("default", "frontend", 80))
	if apiIdx < 0 || frontIdx < 0 {
		t.Fatalf("missing routes:\n%s", s)
	}
	if apiIdx > frontIdx {
		t.Errorf("/api route ordered AFTER / — / would shadow /api\n%s", s)
	}
}

func TestRender_MultiHost(t *testing.T) {
	in := Inputs{
		HTTPPort:  8080,
		HTTPSPort: 8443,
		Ingresses: []networkingv1.Ingress{
			ingress("default", "sites",
				[]networkingv1.IngressRule{
					rule("blog.example.com", pathSpec{"/", "blog", 80}),
					rule("store.example.com", pathSpec{"/", "store", 80}),
				}, nil),
		},
	}
	got, err := Render(in)
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	s := string(got)
	// Both hosts share the single :8080 HTTP listener and pick by
	// route.match.host. Both backends present.
	for _, expect := range []string{
		"host: blog.example.com",
		"host: store.example.com",
		backendName("default", "blog", 80),
		backendName("default", "store", 80),
	} {
		if !strings.Contains(s, expect) {
			t.Errorf("missing %q in render:\n%s", expect, s)
		}
	}
}

func TestRender_HTTPSWithTLSSecret(t *testing.T) {
	in := Inputs{
		HTTPPort:           8080,
		HTTPSPort:          8443,
		TLSCertDir:         "/etc/nvelox/tls",
		EnableTLSListeners: true,
		Ingresses: []networkingv1.Ingress{
			ingress("default", "secure",
				[]networkingv1.IngressRule{
					rule("secure.example.com", pathSpec{"/", "echo", 5678}),
				},
				map[string]string{"secure.example.com": "echo-tls"}),
		},
	}
	got, err := Render(in)
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	s := string(got)
	// HTTPS listener exists, references the materialized cert/key
	// paths the reconciler will have written. Field names MUST be
	// `cert` / `key` (not `cert_file` / `key_file`) — nvelox rejects
	// the unknown fields and refuses to bind the listener.
	tlsBase := TLSFileBase("default", "echo-tls")
	for _, expect := range []string{
		"bind: :8443",
		"protocol: https",
		"server_names:",
		"- secure.example.com",
		"cert: /etc/nvelox/tls/" + tlsBase + ".crt",
		"key: /etc/nvelox/tls/" + tlsBase + ".key",
	} {
		if !strings.Contains(s, expect) {
			t.Errorf("missing %q in render:\n%s", expect, s)
		}
	}
	// HTTP listener does NOT contain this route (TLS routes go to
	// the HTTPS listener, not duplicated).
	if strings.Contains(s, "name: k8s-http") {
		// HTTP listener may exist for unrelated routes; but here
		// there are none, so it should be absent.
		t.Errorf("unexpected HTTP listener for TLS-only ingress:\n%s", s)
	}
}

// namedPortIngress is the fixture shared by the two named-port tests
// below. Backend uses port.Name="http", so the resolver map is
// required to render anything.
func namedPortIngress() networkingv1.Ingress {
	prefix := networkingv1.PathTypePrefix
	return networkingv1.Ingress{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "named"},
		Spec: networkingv1.IngressSpec{
			Rules: []networkingv1.IngressRule{{
				Host: "named.example.com",
				IngressRuleValue: networkingv1.IngressRuleValue{
					HTTP: &networkingv1.HTTPIngressRuleValue{
						Paths: []networkingv1.HTTPIngressPath{{
							Path:     "/",
							PathType: &prefix,
							Backend: networkingv1.IngressBackend{
								Service: &networkingv1.IngressServiceBackend{
									Name: "app",
									Port: networkingv1.ServiceBackendPort{Name: "http"},
								},
							},
						}},
					},
				},
			}},
		},
	}
}

func TestRender_NamedPortDroppedWithoutResolver(t *testing.T) {
	// No ServicePorts map → translator can't turn "http" into a
	// number → route is dropped silently. Preserves the v1 contract:
	// deploys that don't wire the Services informer keep working
	// exactly as before.
	got, err := Render(Inputs{
		HTTPPort:  8080,
		HTTPSPort: 8443,
		Ingresses: []networkingv1.Ingress{namedPortIngress()},
	})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	if string(got) != "{}\n" {
		t.Errorf("expected empty render with no resolver; got:\n%s", string(got))
	}
}

func TestRender_NamedPortResolved(t *testing.T) {
	// With a populated resolver map, the named port becomes a real
	// numeric port and the route renders normally.
	got, err := Render(Inputs{
		HTTPPort:  8080,
		HTTPSPort: 8443,
		Ingresses: []networkingv1.Ingress{namedPortIngress()},
		ServicePorts: map[string]int32{
			"default/app/http": 8080,
		},
	})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	s := string(got)
	// Backend address must carry the RESOLVED numeric port.
	if !strings.Contains(s, "app.default.svc.cluster.local:8080") {
		t.Errorf("expected resolved backend addr in:\n%s", s)
	}
	// Backend name must use the resolved port too.
	if !strings.Contains(s, backendName("default", "app", 8080)) {
		t.Errorf("expected backend name with resolved port in:\n%s", s)
	}
}

func TestRender_NamedPortMissingFromResolverDropped(t *testing.T) {
	// Resolver map exists but doesn't contain this specific port
	// (e.g., user typo, or Services watch hasn't caught up yet).
	// Still dropped — fail-closed beats fail-with-wrong-port.
	got, err := Render(Inputs{
		HTTPPort:  8080,
		HTTPSPort: 8443,
		Ingresses: []networkingv1.Ingress{namedPortIngress()},
		ServicePorts: map[string]int32{
			"default/app/grpc": 9000, // different port name
		},
	})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	if string(got) != "{}\n" {
		t.Errorf("expected empty render when named port not in resolver; got:\n%s", string(got))
	}
}

func TestRender_RuleWithoutHTTP_Skipped(t *testing.T) {
	// A rule with no HTTP block (e.g., TCP-only Ingress shapes that
	// other controllers extend) should be a no-op for us, not crash.
	in := Inputs{
		HTTPPort:  8080,
		HTTPSPort: 8443,
		Ingresses: []networkingv1.Ingress{{
			ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "tcp-only"},
			Spec: networkingv1.IngressSpec{
				Rules: []networkingv1.IngressRule{{Host: "tcp.example.com"}}, // no HTTP
			},
		}},
	}
	got, err := Render(in)
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	if string(got) != "{}\n" {
		t.Errorf("expected empty render for HTTP-less ingress; got:\n%s", string(got))
	}
}

func TestRender_Deterministic(t *testing.T) {
	// Two Ingresses in different declaration orders MUST produce
	// identical output — otherwise the reloader's hash-gate sees
	// false-positive changes and storms nvelox with no-op SIGHUPs.
	a := ingress("ns-a", "first",
		[]networkingv1.IngressRule{rule("a.example.com", pathSpec{"/", "svc-a", 80})}, nil)
	b := ingress("ns-b", "second",
		[]networkingv1.IngressRule{rule("b.example.com", pathSpec{"/", "svc-b", 80})}, nil)

	out1, err := Render(Inputs{HTTPPort: 8080, HTTPSPort: 8443, Ingresses: []networkingv1.Ingress{a, b}})
	if err != nil {
		t.Fatalf("Render order [a,b]: %v", err)
	}
	out2, err := Render(Inputs{HTTPPort: 8080, HTTPSPort: 8443, Ingresses: []networkingv1.Ingress{b, a}})
	if err != nil {
		t.Fatalf("Render order [b,a]: %v", err)
	}
	if string(out1) != string(out2) {
		t.Errorf("non-deterministic output across input orderings\n[a,b]:\n%s\n[b,a]:\n%s", string(out1), string(out2))
	}
}

func TestRender_PortDefaults(t *testing.T) {
	// Zero values for HTTPPort / HTTPSPort fall back to 8080 / 8443.
	// Locks the defaults so production deploys depending on them
	// don't break silently if someone removes the fallback.
	in := Inputs{
		DefaultBackendRoot: "/etc/nvelox/default-www",
	}
	got, err := Render(in)
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	if !strings.Contains(string(got), "bind: :8080") {
		t.Errorf("expected default :8080 bind; got:\n%s", string(got))
	}
}

func TestRender_RedirectHTTPS_TLSHost(t *testing.T) {
	// Annotation set + host has TLS → 301 redirect on HTTP listener
	// + real route still on HTTPS listener.
	i := ingress("default", "secure",
		[]networkingv1.IngressRule{
			rule("secure.example.com", pathSpec{"/", "echo", 5678}),
		},
		map[string]string{"secure.example.com": "echo-tls"})
	i.Annotations = map[string]string{"nvelox.io/redirect-https": "true"}

	got, err := Render(Inputs{
		HTTPPort:           8080,
		HTTPSPort:          8443,
		TLSCertDir:         "/etc/nvelox/tls",
		EnableTLSListeners: true,
		Ingresses:          []networkingv1.Ingress{i},
	})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	s := string(got)

	// HTTP listener exists (for the redirect) AND has a redirect route.
	if !strings.Contains(s, "name: k8s-http") {
		t.Errorf("expected HTTP listener (for redirect route):\n%s", s)
	}
	if !strings.Contains(s, "url: https://${host}${uri}") {
		t.Errorf("expected redirect URL template:\n%s", s)
	}
	if !strings.Contains(s, "code: 301") {
		t.Errorf("expected 301 status code:\n%s", s)
	}
	// HTTPS listener still serves the real backend.
	if !strings.Contains(s, "backend: "+backendName("default", "echo", 5678)) {
		t.Errorf("expected real route on HTTPS listener:\n%s", s)
	}
}

func TestRender_RedirectHTTPS_NoTLSHost(t *testing.T) {
	// Annotation set but host has NO TLS → no redirect (can't
	// redirect to something that doesn't exist). The route still
	// serves over HTTP normally.
	i := ingress("default", "plain",
		[]networkingv1.IngressRule{
			rule("plain.example.com", pathSpec{"/", "echo", 5678}),
		}, nil) // no TLS
	i.Annotations = map[string]string{"nvelox.io/redirect-https": "true"}

	got, err := Render(Inputs{
		HTTPPort:           8080,
		HTTPSPort:          8443,
		EnableTLSListeners: true,
		Ingresses:          []networkingv1.Ingress{i},
	})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	s := string(got)
	if strings.Contains(s, "redirect:") || strings.Contains(s, "url: https://") {
		t.Errorf("unexpected redirect for non-TLS host:\n%s", s)
	}
	// Real route still present.
	if !strings.Contains(s, "backend: "+backendName("default", "echo", 5678)) {
		t.Errorf("expected real HTTP route to survive:\n%s", s)
	}
}

func TestRender_RedirectHTTPS_DedupedPerHost(t *testing.T) {
	// Multiple paths under one TLS host → ONE redirect route, not
	// one per path. Otherwise nvelox would have duplicate match
	// rules with identical conditions, which is at best wasteful
	// and at worst a validation error.
	i := ingress("default", "multi",
		[]networkingv1.IngressRule{
			rule("multi.example.com",
				pathSpec{"/api", "api", 80},
				pathSpec{"/", "frontend", 80},
			),
		},
		map[string]string{"multi.example.com": "multi-tls"})
	i.Annotations = map[string]string{"nvelox.io/redirect-https": "true"}

	got, err := Render(Inputs{
		HTTPPort:           8080,
		HTTPSPort:          8443,
		TLSCertDir:         "/etc/nvelox/tls",
		EnableTLSListeners: true,
		Ingresses:          []networkingv1.Ingress{i},
	})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	s := string(got)
	// Count redirect occurrences — should be exactly 1.
	n := strings.Count(s, "url: https://${host}${uri}")
	if n != 1 {
		t.Errorf("expected exactly 1 redirect route, got %d:\n%s", n, s)
	}
}

func TestRender_RedirectHTTPS_AnnotationFalse_NoRedirect(t *testing.T) {
	// Annotation explicitly false → no redirect even when TLS is
	// present. Verifies the gate is actually checking the parsed
	// value, not just "key present".
	i := ingress("default", "secure",
		[]networkingv1.IngressRule{
			rule("secure.example.com", pathSpec{"/", "echo", 5678}),
		},
		map[string]string{"secure.example.com": "echo-tls"})
	i.Annotations = map[string]string{"nvelox.io/redirect-https": "false"}

	got, err := Render(Inputs{
		HTTPPort:           8080,
		HTTPSPort:          8443,
		TLSCertDir:         "/etc/nvelox/tls",
		EnableTLSListeners: true,
		Ingresses:          []networkingv1.Ingress{i},
	})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	s := string(got)
	if strings.Contains(s, "redirect:") {
		t.Errorf("annotation=false should not produce redirect:\n%s", s)
	}
}

func TestRender_RateLimit_PerSecondOnly(t *testing.T) {
	i := ingress("default", "throttled",
		[]networkingv1.IngressRule{
			rule("api.example.com", pathSpec{"/", "echo", 5678}),
		}, map[string]string{"api.example.com": "api-tls"})
	i.Annotations = map[string]string{"nvelox.io/rate-limit-per-second": "50"}

	got, err := Render(Inputs{
		HTTPPort: 8080, HTTPSPort: 8443, TLSCertDir: "/etc/nvelox/tls",
		EnableTLSListeners: true,
		Ingresses:          []networkingv1.Ingress{i},
	})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	s := string(got)
	for _, expect := range []string{
		"ip_rate_limit:",
		"requests_per_second: 50",
		"burst: 50",
	} {
		if !strings.Contains(s, expect) {
			t.Errorf("missing %q in render:\n%s", expect, s)
		}
	}
}

func TestRender_RateLimit_PerMinuteOnly(t *testing.T) {
	// 600/min → 10/sec (600/60). Burst defaults to the minute value
	// so a single client can spend its whole minute's worth at once.
	i := ingress("default", "throttled-min",
		[]networkingv1.IngressRule{
			rule("api.example.com", pathSpec{"/", "echo", 5678}),
		}, map[string]string{"api.example.com": "api-tls"})
	i.Annotations = map[string]string{"nvelox.io/rate-limit-per-minute": "600"}

	got, err := Render(Inputs{
		HTTPPort: 8080, HTTPSPort: 8443, TLSCertDir: "/etc/nvelox/tls",
		EnableTLSListeners: true,
		Ingresses:          []networkingv1.Ingress{i},
	})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	s := string(got)
	if !strings.Contains(s, "requests_per_second: 10") {
		t.Errorf("expected rps=10 from 600/min, render:\n%s", s)
	}
	if !strings.Contains(s, "burst: 600") {
		t.Errorf("expected burst=600 (per-minute value), render:\n%s", s)
	}
}

func TestRender_RateLimit_PerMinuteCeilDiv(t *testing.T) {
	// 30/min should ceil-div to 1/sec (NOT 0/sec, which would mean
	// "off"). Without the ceil, very low per-minute limits silently
	// disappear.
	i := ingress("default", "low-min",
		[]networkingv1.IngressRule{
			rule("api.example.com", pathSpec{"/", "echo", 5678}),
		}, map[string]string{"api.example.com": "api-tls"})
	i.Annotations = map[string]string{"nvelox.io/rate-limit-per-minute": "30"}

	got, err := Render(Inputs{
		HTTPPort: 8080, HTTPSPort: 8443, TLSCertDir: "/etc/nvelox/tls",
		EnableTLSListeners: true,
		Ingresses:          []networkingv1.Ingress{i},
	})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	s := string(got)
	if !strings.Contains(s, "requests_per_second: 1") {
		t.Errorf("expected rps=1 from 30/min (ceil), render:\n%s", s)
	}
}

func TestRender_RateLimit_BothSet_MoreRestrictiveWins(t *testing.T) {
	// per-second=10 + per-minute=300 → minute is stricter (5/sec).
	// Translator must pick rps=5.
	i := ingress("default", "both",
		[]networkingv1.IngressRule{
			rule("api.example.com", pathSpec{"/", "echo", 5678}),
		}, map[string]string{"api.example.com": "api-tls"})
	i.Annotations = map[string]string{
		"nvelox.io/rate-limit-per-second": "10",
		"nvelox.io/rate-limit-per-minute": "300",
	}

	got, err := Render(Inputs{
		HTTPPort: 8080, HTTPSPort: 8443, TLSCertDir: "/etc/nvelox/tls",
		EnableTLSListeners: true,
		Ingresses:          []networkingv1.Ingress{i},
	})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	s := string(got)
	if !strings.Contains(s, "requests_per_second: 5") {
		t.Errorf("expected most-restrictive rps=5 (from 300/min), render:\n%s", s)
	}
}

func TestRender_RateLimit_BothSet_PerSecondStricter(t *testing.T) {
	// per-second=10 + per-minute=1000 → per-second is stricter
	// (1000/60≈17). Translator must pick rps=10.
	i := ingress("default", "both",
		[]networkingv1.IngressRule{
			rule("api.example.com", pathSpec{"/", "echo", 5678}),
		}, map[string]string{"api.example.com": "api-tls"})
	i.Annotations = map[string]string{
		"nvelox.io/rate-limit-per-second": "10",
		"nvelox.io/rate-limit-per-minute": "1000",
	}

	got, err := Render(Inputs{
		HTTPPort: 8080, HTTPSPort: 8443, TLSCertDir: "/etc/nvelox/tls",
		EnableTLSListeners: true,
		Ingresses:          []networkingv1.Ingress{i},
	})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	s := string(got)
	if !strings.Contains(s, "requests_per_second: 10") {
		t.Errorf("expected most-restrictive rps=10 (from per-second), render:\n%s", s)
	}
}

func TestRender_RateLimit_SharedHTTPListener_NoLimit(t *testing.T) {
	// HTTP-only Ingresses land on the shared k8s-http listener, which never
	// gets an ip_rate_limit: it carries cluster-internal names, and a per-IP
	// limit there throttled internal callers under the forwarded client IP.
	a := ingress("default", "ingress-loose",
		[]networkingv1.IngressRule{
			rule("loose.example.lan", pathSpec{"/", "echo", 5678}),
		}, nil)
	a.Annotations = map[string]string{"nvelox.io/rate-limit-per-second": "100"}

	b := ingress("default", "ingress-tight",
		[]networkingv1.IngressRule{
			rule("tight.example.lan", pathSpec{"/", "echo", 5678}),
		}, nil)
	b.Annotations = map[string]string{"nvelox.io/rate-limit-per-minute": "600"}

	got, err := Render(Inputs{
		HTTPPort: 8080, HTTPSPort: 8443,
		Ingresses: []networkingv1.Ingress{a, b},
	})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	if s := string(got); strings.Contains(s, "ip_rate_limit") {
		t.Errorf("shared k8s-http listener must not get ip_rate_limit:\n%s", s)
	}
}

func TestRender_RateLimit_HTTPSHostLimited_HTTPListenerNot(t *testing.T) {
	// One Ingress with a TLS public host and a plain-HTTP internal host (the
	// api.example.com + api.example.lan shape). The annotation limits the
	// HTTPS listener; the shared k8s-http listener (internal host + the
	// HTTP→HTTPS redirect) stays unlimited.
	i := ingress("default", "api",
		[]networkingv1.IngressRule{
			rule("api.example.com", pathSpec{"/", "echo", 5678}),
			rule("api.example.lan", pathSpec{"/", "echo", 5678}),
		}, map[string]string{"api.example.com": "api-tls"})
	i.Annotations = map[string]string{
		"nvelox.io/rate-limit-per-minute": "20000",
		"nvelox.io/redirect-https":        "true",
	}

	got, err := Render(Inputs{
		HTTPPort: 8080, HTTPSPort: 8443, TLSCertDir: "/etc/nvelox/tls",
		EnableTLSListeners: true,
		Ingresses:          []networkingv1.Ingress{i},
	})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	var cfg struct {
		Listeners []struct {
			Name        string                 `json:"name"`
			IPRateLimit map[string]interface{} `json:"ip_rate_limit"`
		} `json:"listeners"`
	}
	if err := yaml.Unmarshal(got, &cfg); err != nil {
		t.Fatalf("unmarshal render: %v\n%s", err, got)
	}
	var sawHTTP, sawHTTPS bool
	for _, l := range cfg.Listeners {
		switch {
		case l.Name == "k8s-http":
			sawHTTP = true
			if l.IPRateLimit != nil {
				t.Errorf("k8s-http listener got ip_rate_limit %v", l.IPRateLimit)
			}
		case strings.HasPrefix(l.Name, "https-"):
			sawHTTPS = true
			if l.IPRateLimit == nil || l.IPRateLimit["requests_per_second"] != float64(334) {
				t.Errorf("HTTPS listener %s: want ip_rate_limit rps 334 (20000/min), got %v", l.Name, l.IPRateLimit)
			}
		}
	}
	if !sawHTTP || !sawHTTPS {
		t.Fatalf("expected both a k8s-http and an https- listener, got %+v", cfg.Listeners)
	}
}

func TestRender_RateLimit_NoAnnotation_NoBlock(t *testing.T) {
	// Sanity: zero annotations → no ip_rate_limit block. Listener
	// stays at default (no limit).
	i := ingress("default", "plain",
		[]networkingv1.IngressRule{
			rule("api.example.com", pathSpec{"/", "echo", 5678}),
		}, nil)
	got, err := Render(Inputs{
		HTTPPort: 8080, HTTPSPort: 8443,
		Ingresses: []networkingv1.Ingress{i},
	})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	if strings.Contains(string(got), "ip_rate_limit") {
		t.Errorf("unexpected ip_rate_limit block without annotation:\n%s", string(got))
	}
}

func TestRender_StickyCookie_Attached(t *testing.T) {
	i := ingress("default", "sticky",
		[]networkingv1.IngressRule{
			rule("app.example.com", pathSpec{"/", "echo", 5678}),
		}, nil)
	i.Annotations = map[string]string{"nvelox.io/sticky-cookie": "NVELOX_SRV"}

	got, err := Render(Inputs{
		HTTPPort: 8080, HTTPSPort: 8443,
		Ingresses: []networkingv1.Ingress{i},
	})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	s := string(got)
	for _, expect := range []string{
		"sticky_session:",
		"type: cookie",
		"cookie_name: NVELOX_SRV",
		"ttl: 1h",
	} {
		if !strings.Contains(s, expect) {
			t.Errorf("missing %q in render:\n%s", expect, s)
		}
	}
}

func TestRender_StickyCookie_NoAnnotation_NoBlock(t *testing.T) {
	i := ingress("default", "plain",
		[]networkingv1.IngressRule{
			rule("app.example.com", pathSpec{"/", "echo", 5678}),
		}, nil)
	got, err := Render(Inputs{
		HTTPPort: 8080, HTTPSPort: 8443,
		Ingresses: []networkingv1.Ingress{i},
	})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	if strings.Contains(string(got), "sticky_session") {
		t.Errorf("unexpected sticky_session block:\n%s", string(got))
	}
}

func TestRender_StickyCookie_FirstWinsAcrossIngresses(t *testing.T) {
	// Two Ingresses pointing at the same backend with different
	// sticky-cookie names. Backends dedupe by name; sticky resolves
	// first-wins based on iteration order. Iteration order is
	// stable (sorted by ns/name), so "a-first" comes before
	// "b-second" → "from-a" wins.
	a := ingress("default", "a-first",
		[]networkingv1.IngressRule{
			rule("a.example.com", pathSpec{"/", "echo", 5678}),
		}, nil)
	a.Annotations = map[string]string{"nvelox.io/sticky-cookie": "from-a"}

	b := ingress("default", "b-second",
		[]networkingv1.IngressRule{
			rule("b.example.com", pathSpec{"/", "echo", 5678}),
		}, nil)
	b.Annotations = map[string]string{"nvelox.io/sticky-cookie": "from-b"}

	got, err := Render(Inputs{
		HTTPPort: 8080, HTTPSPort: 8443,
		Ingresses: []networkingv1.Ingress{b, a}, // intentionally reversed
	})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	s := string(got)
	if !strings.Contains(s, "cookie_name: from-a") {
		t.Errorf("expected cookie_name=from-a (stable sort puts a-first before b-second), render:\n%s", s)
	}
	if strings.Contains(s, "cookie_name: from-b") {
		t.Errorf("loser cookie name should not appear, render:\n%s", s)
	}
}

func TestRender_StickyCookie_AppliesOnlyToReferencedBackend(t *testing.T) {
	// Ingress with sticky-cookie references service "sticky-svc".
	// A second Ingress (no annotation) references "plain-svc".
	// Only the first backend should carry the sticky block.
	s1 := ingress("default", "sticky-one",
		[]networkingv1.IngressRule{
			rule("sticky.example.com", pathSpec{"/", "sticky-svc", 80}),
		}, nil)
	s1.Annotations = map[string]string{"nvelox.io/sticky-cookie": "SESS"}

	s2 := ingress("default", "plain-one",
		[]networkingv1.IngressRule{
			rule("plain.example.com", pathSpec{"/", "plain-svc", 80}),
		}, nil)

	got, err := Render(Inputs{
		HTTPPort: 8080, HTTPSPort: 8443,
		Ingresses: []networkingv1.Ingress{s1, s2},
	})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	s := string(got)
	// Exactly one sticky_session block.
	if n := strings.Count(s, "sticky_session"); n != 1 {
		t.Errorf("expected 1 sticky_session block, got %d:\n%s", n, s)
	}
	if !strings.Contains(s, "cookie_name: SESS") {
		t.Errorf("expected cookie_name=SESS, render:\n%s", s)
	}
}

func TestRender_AllowCIDRs_HTTP(t *testing.T) {
	// Per-Ingress allow-cidrs on HTTP must NEVER attach globally to k8s-http;
	// it isolates onto a host-scoped HTTP listener with route ACL rules.
	i := ingress("default", "internal-only",
		[]networkingv1.IngressRule{
			rule("internal.example.com", pathSpec{"/", "echo", 5678}),
		}, nil)
	i.Annotations = map[string]string{"nvelox.io/allow-cidrs": "10.0.0.0/8,192.168.0.0/16"}

	got, err := Render(Inputs{
		HTTPPort: 8080, HTTPSPort: 8443,
		Ingresses: []networkingv1.Ingress{i},
	})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	s := string(got)
	for _, expect := range []string{
		"acl:",
		"action: allow",
		"- 10.0.0.0/8",
		"- 192.168.0.0/16",
		"action: deny",
		"status: 403",
		"server_names:",
		"- internal.example.com",
	} {
		if !strings.Contains(s, expect) {
			t.Errorf("missing %q in render:\n%s", expect, s)
		}
	}
	if strings.Contains(s, "ip_allowlist:") {
		t.Errorf("HTTP allow-cidrs must use host-scoped ACL, not listener ip_allowlist:\n%s", s)
	}
}

func TestRender_DenyCIDRs_HTTP(t *testing.T) {
	i := ingress("default", "blocklist",
		[]networkingv1.IngressRule{
			rule("public.example.com", pathSpec{"/", "echo", 5678}),
		}, nil)
	i.Annotations = map[string]string{"nvelox.io/deny-cidrs": "1.2.3.0/24"}

	got, err := Render(Inputs{
		HTTPPort: 8080, HTTPSPort: 8443,
		Ingresses: []networkingv1.Ingress{i},
	})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	s := string(got)
	for _, expect := range []string{
		"acl:",
		"action: deny",
		"- 1.2.3.0/24",
		"status: 403",
		"- public.example.com",
	} {
		if !strings.Contains(s, expect) {
			t.Errorf("missing %q in render:\n%s", expect, s)
		}
	}
	if strings.Contains(s, "ip_denylist:") {
		t.Errorf("HTTP deny-cidrs must use host-scoped ACL, not global ip_denylist:\n%s", s)
	}
}

func TestRender_CIDRs_HTTPIsolatedPerHost(t *testing.T) {
	// Two HTTP Ingresses on different hosts with different denies must get
	// separate host-scoped HTTP listeners so neither leaks onto k8s-http or
	// onto the other host.
	a := ingress("default", "blocklist-a",
		[]networkingv1.IngressRule{
			rule("a.example.com", pathSpec{"/", "echo", 5678}),
		}, nil)
	a.Annotations = map[string]string{"nvelox.io/deny-cidrs": "1.2.3.0/24"}

	b := ingress("default", "blocklist-b",
		[]networkingv1.IngressRule{
			rule("b.example.com", pathSpec{"/", "echo", 5678}),
		}, nil)
	b.Annotations = map[string]string{"nvelox.io/deny-cidrs": "5.6.7.0/24"}

	open := ingress("default", "open",
		[]networkingv1.IngressRule{
			rule("open.example.com", pathSpec{"/", "echo", 5678}),
		}, nil)

	got, err := Render(Inputs{
		HTTPPort: 8080, HTTPSPort: 8443,
		Ingresses: []networkingv1.Ingress{a, b, open},
	})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	var cfg nveloxConfig
	if err := yaml.Unmarshal(got, &cfg); err != nil {
		t.Fatalf("unmarshal: %v\n%s", err, got)
	}
	if len(cfg.Listeners) != 3 {
		t.Fatalf("expected 3 HTTP listeners (k8s-http + a + b), got %d:\n%s", len(cfg.Listeners), got)
	}
	for _, l := range cfg.Listeners {
		switch {
		case l.Name == "k8s-http":
			if !l.DefaultServer {
				t.Errorf("k8s-http must be default_server when host-scoped HTTP listeners exist")
			}
			if len(l.IPAllowlist) > 0 || len(l.IPDenylist) > 0 || len(l.ACL) > 0 {
				t.Errorf("k8s-http must not inherit per-Ingress CIDRs/ACLs: %+v", l)
			}
		case len(l.ServerNames) == 1 && l.ServerNames[0] == "a.example.com":
			if len(l.ACL) != 1 || len(l.ACL[0].Match.SourceIP) != 1 || l.ACL[0].Match.SourceIP[0] != "1.2.3.0/24" {
				t.Errorf("a.example.com unexpected ACL: %+v", l.ACL)
			}
		case len(l.ServerNames) == 1 && l.ServerNames[0] == "b.example.com":
			if len(l.ACL) != 1 || len(l.ACL[0].Match.SourceIP) != 1 || l.ACL[0].Match.SourceIP[0] != "5.6.7.0/24" {
				t.Errorf("b.example.com unexpected ACL: %+v", l.ACL)
			}
		default:
			t.Errorf("unexpected listener: %+v", l)
		}
	}
}

func TestRender_CIDRs_DedupWithinIngress(t *testing.T) {
	a := ingress("default", "dupe-a",
		[]networkingv1.IngressRule{
			rule("a.example.com", pathSpec{"/", "echo", 5678}),
		}, nil)
	a.Annotations = map[string]string{"nvelox.io/deny-cidrs": "1.2.3.0/24,1.2.3.0/24"}

	got, err := Render(Inputs{
		HTTPPort: 8080, HTTPSPort: 8443,
		Ingresses: []networkingv1.Ingress{a},
	})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	if n := strings.Count(string(got), "- 1.2.3.0/24"); n != 1 {
		t.Errorf("expected exactly 1 occurrence of 1.2.3.0/24, got %d:\n%s", n, string(got))
	}
}

func TestRender_CIDRs_HTTPSIsolation(t *testing.T) {
	// HTTPS hosts get their own listener; an allowlist on one
	// HTTPS Ingress must NOT spill onto another HTTPS host's
	// listener.
	a := ingress("default", "secure-strict",
		[]networkingv1.IngressRule{
			rule("strict.example.com", pathSpec{"/", "echo", 5678}),
		},
		map[string]string{"strict.example.com": "strict-tls"})
	a.Annotations = map[string]string{"nvelox.io/allow-cidrs": "10.0.0.0/8"}

	b := ingress("default", "secure-open",
		[]networkingv1.IngressRule{
			rule("open.example.com", pathSpec{"/", "echo", 5678}),
		},
		map[string]string{"open.example.com": "open-tls"})

	got, err := Render(Inputs{
		HTTPPort: 8080, HTTPSPort: 8443,
		TLSCertDir:         "/etc/nvelox/tls",
		EnableTLSListeners: true,
		Ingresses:          []networkingv1.Ingress{a, b},
	})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	s := string(got)
	// Exactly ONE ip_allowlist block — for the strict listener only.
	if n := strings.Count(s, "ip_allowlist"); n != 1 {
		t.Errorf("expected 1 ip_allowlist (strict host only), got %d:\n%s", n, s)
	}
}

func TestRender_CIDRs_NoAnnotation_NoFilter(t *testing.T) {
	i := ingress("default", "plain",
		[]networkingv1.IngressRule{
			rule("a.example.com", pathSpec{"/", "echo", 5678}),
		}, nil)
	got, err := Render(Inputs{
		HTTPPort: 8080, HTTPSPort: 8443,
		Ingresses: []networkingv1.Ingress{i},
	})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	s := string(got)
	if strings.Contains(s, "ip_allowlist") || strings.Contains(s, "ip_denylist") {
		t.Errorf("no annotation should produce no filter blocks:\n%s", s)
	}
}

func TestRender_StripPrefix(t *testing.T) {
	i := ingress("default", "api",
		[]networkingv1.IngressRule{
			rule("api.example.com", pathSpec{"/api/v1", "echo", 5678}),
		}, nil)
	i.Annotations = map[string]string{"nvelox.io/strip-prefix": "/api"}

	got, err := Render(Inputs{
		HTTPPort: 8080, HTTPSPort: 8443,
		Ingresses: []networkingv1.Ingress{i},
	})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	s := string(got)
	// Route swaps path_prefix for boundary-anchored path_regex + rewrite.
	for _, expect := range []string{
		`path_regex: ^/api/v1(?:/(.*))?$`,
		`path: /v1/$1`,
	} {
		if !strings.Contains(s, expect) {
			t.Errorf("missing %q in render:\n%s", expect, s)
		}
	}
	// And the old path_prefix is gone.
	if strings.Contains(s, "path_prefix: /api/v1") {
		t.Errorf("path_prefix should be replaced by path_regex when stripping:\n%s", s)
	}
}

func TestRender_StripPrefix_NoMatch_LeavesRouteAlone(t *testing.T) {
	// Strip prefix doesn't match the route's path → no rewrite,
	// no regex switch. Original path_prefix preserved.
	i := ingress("default", "frontend",
		[]networkingv1.IngressRule{
			rule("frontend.example.com", pathSpec{"/", "echo", 5678}),
		}, nil)
	i.Annotations = map[string]string{"nvelox.io/strip-prefix": "/api"}

	got, err := Render(Inputs{
		HTTPPort: 8080, HTTPSPort: 8443,
		Ingresses: []networkingv1.Ingress{i},
	})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	s := string(got)
	if strings.Contains(s, "rewrite") || strings.Contains(s, "path_regex") {
		t.Errorf("non-matching strip-prefix should not produce rewrite:\n%s", s)
	}
	if !strings.Contains(s, "path_prefix: /") {
		t.Errorf("original path_prefix should survive:\n%s", s)
	}
}

func TestRender_StripPrefix_FullPath(t *testing.T) {
	// Strip-prefix equals the path exactly → rewrite uses just $1.
	i := ingress("default", "api",
		[]networkingv1.IngressRule{
			rule("api.example.com", pathSpec{"/api", "echo", 5678}),
		}, nil)
	i.Annotations = map[string]string{"nvelox.io/strip-prefix": "/api"}

	got, err := Render(Inputs{
		HTTPPort: 8080, HTTPSPort: 8443,
		Ingresses: []networkingv1.Ingress{i},
	})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	s := string(got)
	if !strings.Contains(s, "path_regex: ^/api(?:/(.*))?$") {
		t.Errorf("expected boundary-anchored regex for full-path strip:\n%s", s)
	}
	if !strings.Contains(s, "path: /$1") {
		t.Errorf("expected /$1 rewrite when path == strip-prefix:\n%s", s)
	}
}

func TestRender_RequestResponseHeaders(t *testing.T) {
	i := ingress("default", "headered",
		[]networkingv1.IngressRule{
			rule("app.example.com", pathSpec{"/", "echo", 5678}),
		}, nil)
	i.Annotations = map[string]string{
		"nvelox.io/request-headers":  "X-Forwarded-By: nvelox\nX-Env: prod",
		"nvelox.io/response-headers": "Strict-Transport-Security: max-age=31536000",
	}

	got, err := Render(Inputs{
		HTTPPort: 8080, HTTPSPort: 8443,
		Ingresses: []networkingv1.Ingress{i},
	})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	s := string(got)
	for _, expect := range []string{
		"headers:",
		"request_add:",
		"X-Forwarded-By: nvelox",
		"X-Env: prod",
		"response_add:",
		"Strict-Transport-Security: max-age=31536000",
	} {
		if !strings.Contains(s, expect) {
			t.Errorf("missing %q in render:\n%s", expect, s)
		}
	}
}

func TestRender_Headers_NoAnnotation_NoBlock(t *testing.T) {
	i := ingress("default", "plain",
		[]networkingv1.IngressRule{
			rule("app.example.com", pathSpec{"/", "echo", 5678}),
		}, nil)
	got, err := Render(Inputs{
		HTTPPort: 8080, HTTPSPort: 8443,
		Ingresses: []networkingv1.Ingress{i},
	})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	if strings.Contains(string(got), "headers:") {
		t.Errorf("no header annotations should produce no headers block:\n%s", string(got))
	}
}

func TestRender_EndpointAddresses_OverrideServiceDNS(t *testing.T) {
	// When EndpointAddresses has entries for a backend, the
	// translator emits one server per pod IP and skips the
	// Service-DNS fallback. Proves the per-pod routing path.
	i := ingress("default", "echo",
		[]networkingv1.IngressRule{
			rule("api.example.com", pathSpec{"/", "echo", 5678}),
		}, nil)

	got, err := Render(Inputs{
		HTTPPort: 8080, HTTPSPort: 8443,
		Ingresses: []networkingv1.Ingress{i},
		EndpointAddresses: map[string][]string{
			"default/echo/5678": {"10.1.0.5:5678", "10.1.0.6:5678", "10.1.0.7:5678"},
		},
	})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	s := string(got)
	for _, expect := range []string{
		"- 10.1.0.5:5678",
		"- 10.1.0.6:5678",
		"- 10.1.0.7:5678",
	} {
		if !strings.Contains(s, expect) {
			t.Errorf("missing %q in render:\n%s", expect, s)
		}
	}
	// Service DNS fallback must NOT appear when we have endpoints.
	if strings.Contains(s, "echo.default.svc.cluster.local") {
		t.Errorf("Service DNS fallback present when EndpointAddresses set:\n%s", s)
	}
}

func TestRender_EndpointAddresses_EmptyFallsBackToServiceDNS(t *testing.T) {
	// Empty EndpointAddresses for a backend → Service DNS fallback,
	// preserving v1 behavior. Same path fires when endpoints
	// haven't synced yet on a fresh Service.
	i := ingress("default", "echo",
		[]networkingv1.IngressRule{
			rule("api.example.com", pathSpec{"/", "echo", 5678}),
		}, nil)
	got, err := Render(Inputs{
		HTTPPort: 8080, HTTPSPort: 8443,
		Ingresses: []networkingv1.Ingress{i},
		EndpointAddresses: map[string][]string{
			"default/echo/5678": {}, // explicitly empty
		},
	})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	if !strings.Contains(string(got), "echo.default.svc.cluster.local:5678") {
		t.Errorf("expected Service DNS fallback when endpoints empty:\n%s", string(got))
	}
}

func TestRender_BackendNameStable(t *testing.T) {
	// Backend name is the join key between routes and backends — if
	// it ever changes (e.g., adding the protocol to the name), the
	// route's `backend: …` reference has to track. This test pins
	// the format so a thoughtless refactor breaks loudly.
	in := Inputs{
		HTTPPort:  8080,
		HTTPSPort: 8443,
		Ingresses: []networkingv1.Ingress{
			ingress("prod", "api",
				[]networkingv1.IngressRule{rule("api.example.com", pathSpec{"/", "api-svc", 8443})}, nil),
		},
	}
	got, err := Render(in)
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	s := string(got)
	// Format: k8s-<ns>.<svc>-<port>-<hash12>
	want := backendName("prod", "api-svc", 8443)
	if !strings.HasPrefix(want, "k8s-prod.api-svc-8443-") || len(want) != len("k8s-prod.api-svc-8443-")+12 {
		t.Fatalf("unexpected canonical backendName format: %q", want)
	}
	if !strings.Contains(s, "name: "+want) {
		t.Errorf("backend name format changed; expected %q in:\n%s", want, s)
	}
	if !strings.Contains(s, "backend: "+want) {
		t.Errorf("route reference doesn't match backend name; expected %q in:\n%s", want, s)
	}
}

// TestRender_TrustedProxies_EmittedOnEveryListener verifies the global
// TrustedProxies list lands on EVERY generated listener (HTTP catch-all
// + each HTTPS site). This is what makes nvelox APPEND to an upstream's
// X-Forwarded-For instead of overwriting it — the fix for client-IP
// loss when this nvelox runs behind an edge GW.
func TestRender_TrustedProxies_EmittedOnEveryListener(t *testing.T) {
	in := Inputs{
		HTTPPort:           8080,
		HTTPSPort:          8443,
		TLSCertDir:         "/etc/nvelox/tls",
		TrustedProxies:     []string{"10.0.0.0/8", "192.168.0.0/16"},
		EnableTLSListeners: true,
		Ingresses: []networkingv1.Ingress{
			ingress("ns", "plain", []networkingv1.IngressRule{
				rule("http.example.com", pathSpec{"/", "web", 80}),
			}, nil),
			ingress("ns", "secure", []networkingv1.IngressRule{
				rule("tls.example.com", pathSpec{"/", "web", 80}),
			}, map[string]string{"tls.example.com": "tls-secret"}),
		},
	}
	got, err := Render(in)
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	s := string(got)
	// Two listeners (one HTTP, one HTTPS) → trusted_proxies appears twice,
	// each carrying both CIDRs.
	if n := strings.Count(s, "trusted_proxies:"); n != 2 {
		t.Errorf("expected trusted_proxies on 2 listeners, found %d block(s):\n%s", n, s)
	}
	if !strings.Contains(s, "10.0.0.0/8") || !strings.Contains(s, "192.168.0.0/16") {
		t.Errorf("trusted_proxies CIDRs missing from output:\n%s", s)
	}
}

// TestRender_TrustedProxies_OmittedWhenUnset guards the safe default:
// with no TrustedProxies, the field must NOT appear (omitempty), so a
// true-edge deployment keeps overwriting forged XFF rather than trusting
// nobody-knows-who.
func TestRender_TrustedProxies_OmittedWhenUnset(t *testing.T) {
	got, err := Render(Inputs{
		HTTPPort:  8080,
		HTTPSPort: 8443,
		Ingresses: []networkingv1.Ingress{
			ingress("ns", "plain", []networkingv1.IngressRule{
				rule("http.example.com", pathSpec{"/", "web", 80}),
			}, nil),
		},
	})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	if strings.Contains(string(got), "trusted_proxies") {
		t.Errorf("trusted_proxies must be omitted when unset:\n%s", string(got))
	}
}

// --- Regression tests for SEC-IC-1..3 and BUG-IC-1..4 ---

// SEC-IC-1: Hyphen-flattening across namespaces must never collide for
// backend names, TLS file paths, or listener names.
func TestSEC_IC_1_NoCrossNamespaceHyphenCollisions(t *testing.T) {
	if b1, b2 := backendName("a-b", "c", 80), backendName("a", "b-c", 80); b1 == b2 {
		t.Fatalf("backendName collision: %q == %q", b1, b2)
	}
	if f1, f2 := TLSFileBase("a-b", "c"), TLSFileBase("a", "b-c"); f1 == f2 {
		t.Fatalf("TLSFileBase collision: %q == %q", f1, f2)
	}
	if l1, l2 := listenerName("https", "a-b", "c", "x.test"), listenerName("https", "a", "b-c", "x.test"); l1 == l2 {
		t.Fatalf("listenerName collision: %q == %q", l1, l2)
	}

	ing1 := ingress("a-b", "c", []networkingv1.IngressRule{
		rule("one.example.com", pathSpec{"/", "c", 80}),
	}, map[string]string{"one.example.com": "c"})
	ing2 := ingress("a", "b-c", []networkingv1.IngressRule{
		rule("two.example.com", pathSpec{"/", "b-c", 80}),
	}, map[string]string{"two.example.com": "b-c"})

	got, err := Render(Inputs{
		HTTPPort: 8080, HTTPSPort: 8443, TLSCertDir: "/etc/nvelox/tls",
		EnableTLSListeners: true,
		Ingresses:          []networkingv1.Ingress{ing1, ing2},
	})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	var cfg nveloxConfig
	if err := yaml.Unmarshal(got, &cfg); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(cfg.Backends) != 2 {
		t.Fatalf("expected 2 distinct backends, got %d:\n%s", len(cfg.Backends), got)
	}
	if cfg.Backends[0].Name == cfg.Backends[1].Name {
		t.Fatalf("backends collided: %+v", cfg.Backends)
	}
	if len(cfg.Listeners) != 2 {
		t.Fatalf("expected 2 distinct HTTPS listeners, got %d:\n%s", len(cfg.Listeners), got)
	}
	if cfg.Listeners[0].TLS.Cert == cfg.Listeners[1].TLS.Cert {
		t.Fatalf("TLS cert paths collided: %s", cfg.Listeners[0].TLS.Cert)
	}
	if cfg.Listeners[0].Name == cfg.Listeners[1].Name {
		t.Fatalf("listener names collided: %s", cfg.Listeners[0].Name)
	}
}

// SEC-IC-2: Fail-closed allow-cidrs emits an unconditional 403 deny ACL for
// the broken Ingress's routes and never fails open or affects neighbours.
func TestSEC_IC_2_AllowCIDRsFailClosedAndHTTPIsolation(t *testing.T) {
	brokenHTTP := ingress("default", "broken-http",
		[]networkingv1.IngressRule{rule("broken.example.com", pathSpec{"/admin", "echo", 80})}, nil)
	brokenHTTP.Annotations = map[string]string{"nvelox.io/allow-cidrs": "10.0.0.0/8,not-a-cidr"}

	healthyHTTP := ingress("default", "healthy-http",
		[]networkingv1.IngressRule{rule("healthy.example.com", pathSpec{"/", "echo", 80})}, nil)

	brokenHTTPS := ingress("default", "broken-https",
		[]networkingv1.IngressRule{rule("secure.example.com", pathSpec{"/", "echo", 80})},
		map[string]string{"secure.example.com": "sec-tls"})
	brokenHTTPS.Annotations = map[string]string{"nvelox.io/allow-cidrs": "garbage"}

	got, err := Render(Inputs{
		HTTPPort: 8080, HTTPSPort: 8443, TLSCertDir: "/etc/nvelox/tls",
		EnableTLSListeners: true,
		Ingresses:          []networkingv1.Ingress{brokenHTTP, healthyHTTP, brokenHTTPS},
	})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	var cfg nveloxConfig
	if err := yaml.Unmarshal(got, &cfg); err != nil {
		t.Fatalf("unmarshal: %v\n%s", err, got)
	}
	var sawK8sHTTP, sawBrokenHTTP, sawBrokenHTTPS bool
	for _, l := range cfg.Listeners {
		switch {
		case l.Name == "k8s-http":
			sawK8sHTTP = true
			if len(l.IPAllowlist) > 0 || len(l.IPDenylist) > 0 || len(l.ACL) > 0 {
				t.Errorf("k8s-http leaked ACL/CIDR from broken Ingress: %+v", l)
			}
			if !l.DefaultServer {
				t.Errorf("k8s-http must be default_server when host-scoped HTTP listener exists")
			}
		case l.Protocol == "http" && len(l.ServerNames) == 1 && l.ServerNames[0] == "broken.example.com":
			sawBrokenHTTP = true
			if len(l.ACL) != 1 || l.ACL[0].Action != "deny" || l.ACL[0].Status != 403 || len(l.ACL[0].Match.SourceIP) != 0 || l.ACL[0].Match.PathPrefix != "/admin" {
				t.Errorf("broken HTTP host expected fail-closed 403 ACL on /admin, got %+v", l.ACL)
			}
		case l.Protocol == "https" && len(l.ServerNames) == 1 && l.ServerNames[0] == "secure.example.com":
			sawBrokenHTTPS = true
			if len(l.IPAllowlist) != 0 {
				t.Errorf("broken HTTPS host must not set ip_allowlist: %+v", l.IPAllowlist)
			}
			if len(l.ACL) != 1 || l.ACL[0].Action != "deny" || l.ACL[0].Status != 403 {
				t.Errorf("broken HTTPS host expected fail-closed 403 ACL, got %+v", l.ACL)
			}
		}
	}
	if !sawK8sHTTP || !sawBrokenHTTP || !sawBrokenHTTPS {
		t.Fatalf("missing expected listeners (k8s-http=%v broken-http=%v broken-https=%v):\n%s",
			sawK8sHTTP, sawBrokenHTTP, sawBrokenHTTPS, got)
	}
}

// SEC-IC-3: Missing/invalid TLS Secrets are skipped when ValidTLSSecrets is
// populated, never downgraded to HTTP, while valid HTTPS Ingresses survive.
func TestSEC_IC_3_ValidTLSSecretsSkipsMissingSecret(t *testing.T) {
	good := ingress("prod", "good",
		[]networkingv1.IngressRule{rule("good.example.com", pathSpec{"/", "svc-good", 80})},
		map[string]string{"good.example.com": "good-tls"})
	good.Annotations = map[string]string{"nvelox.io/redirect-https": "true"}

	bad := ingress("prod", "missing",
		[]networkingv1.IngressRule{rule("missing.example.com", pathSpec{"/", "svc-bad", 80})},
		map[string]string{"missing.example.com": "missing-tls"})
	bad.Annotations = map[string]string{"nvelox.io/redirect-https": "true"}

	got, err := Render(Inputs{
		HTTPPort: 8080, HTTPSPort: 8443, TLSCertDir: "/etc/nvelox/tls",
		EnableTLSListeners: true,
		ValidTLSSecrets: map[types.NamespacedName]bool{
			{Namespace: "prod", Name: "good-tls"}: true,
		},
		Ingresses: []networkingv1.Ingress{good, bad},
	})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	s := string(got)
	if !strings.Contains(s, "good.example.com") {
		t.Errorf("valid HTTPS host missing:\n%s", s)
	}
	if strings.Contains(s, "missing.example.com") || strings.Contains(s, "missing-tls") {
		t.Errorf("missing TLS secret host must be skipped (not emitted on HTTPS or downgraded to HTTP):\n%s", s)
	}
}

// SEC-IC-3: Oldest CreationTimestamp namespace owns a host across namespaces,
// and same-namespace multiple Ingresses on the same TLS host deduplicate to a
// single HTTPS listener (case-insensitively).
func TestSEC_IC_3_CrossNamespaceHostOwnershipAndTLSDedupe(t *testing.T) {
	t0 := metav1.NewTime(time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC))
	t1 := metav1.NewTime(time.Date(2026, 1, 1, 10, 5, 0, 0, time.UTC))
	t2 := metav1.NewTime(time.Date(2026, 1, 1, 10, 10, 0, 0, time.UTC))

	// Owner is in "zzz-prod" (sorts alphabetically AFTER "aaa-attacker"),
	// but has the older CreationTimestamp.
	owner := ingress("zzz-prod", "app",
		[]networkingv1.IngressRule{rule("App.Example.Com", pathSpec{"/app", "prod-svc", 80})},
		map[string]string{"App.Example.Com": "prod-tls-1"})
	owner.CreationTimestamp = t0

	// Attacker in another namespace tries to hijack the same host with another cert.
	attacker := ingress("aaa-attacker", "hijack",
		[]networkingv1.IngressRule{rule("app.example.com", pathSpec{"/", "evil-svc", 80})},
		map[string]string{"app.example.com": "evil-tls"})
	attacker.CreationTimestamp = t1

	// Second Ingress in the SAME owning namespace shares the host with another secret name.
	sameNS := ingress("zzz-prod", "admin",
		[]networkingv1.IngressRule{rule("app.example.com", pathSpec{"/admin", "admin-svc", 80})},
		map[string]string{"app.example.com": "prod-tls-2"})
	sameNS.CreationTimestamp = t2

	got, err := Render(Inputs{
		HTTPPort: 8080, HTTPSPort: 8443, TLSCertDir: "/etc/nvelox/tls",
		EnableTLSListeners: true,
		Ingresses:          []networkingv1.Ingress{attacker, sameNS, owner},
	})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	var cfg nveloxConfig
	if err := yaml.Unmarshal(got, &cfg); err != nil {
		t.Fatalf("unmarshal: %v\n%s", err, got)
	}
	if len(cfg.Listeners) != 1 {
		t.Fatalf("expected exactly 1 deduplicated HTTPS listener for app.example.com, got %d:\n%s", len(cfg.Listeners), got)
	}
	l := cfg.Listeners[0]
	if !strings.Contains(l.TLS.Cert, TLSFileBase("zzz-prod", "prod-tls-1")) {
		t.Errorf("oldest owner's TLS cert should win, got %s", l.TLS.Cert)
	}
	if len(l.Routes) != 2 {
		t.Fatalf("expected 2 routes from owning namespace (app + admin), got %d:\n%s", len(l.Routes), got)
	}
	if strings.Contains(string(got), "evil-svc") || strings.Contains(string(got), "evil-tls") {
		t.Errorf("cross-namespace attacker route/cert leaked into config:\n%s", got)
	}
}

// BUG-IC-1: When EnableTLSListeners is false (--watch-tls-secrets=false),
// spec.tls[] is ignored and plain HTTP :8080 routes are emitted with zero
// HTTPS listeners and zero 301 redirects.
func TestBUG_IC_1_EnableTLSListenersFalseEmitsPlainHTTPOnly(t *testing.T) {
	i := ingress("default", "edge-tls",
		[]networkingv1.IngressRule{
			rule("app.example.com", pathSpec{"/", "echo", 5678}),
		},
		map[string]string{"app.example.com": "unused-tls"})
	i.Annotations = map[string]string{"nvelox.io/redirect-https": "true"}

	got, err := Render(Inputs{
		HTTPPort:           8080,
		HTTPSPort:          8443,
		TLSCertDir:         "/etc/nvelox/tls",
		EnableTLSListeners: false,
		Ingresses:          []networkingv1.Ingress{i},
	})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	s := string(got)
	if strings.Contains(s, "protocol: https") || strings.Contains(s, ":8443") || strings.Contains(s, "redirect:") {
		t.Errorf("EnableTLSListeners=false must emit zero HTTPS listeners or redirects:\n%s", s)
	}
	if !strings.Contains(s, "protocol: http") || !strings.Contains(s, "host: app.example.com") {
		t.Errorf("EnableTLSListeners=false must still serve host on plain HTTP :8080:\n%s", s)
	}
}

// BUG-IC-3: PathTypeExact uses ^QuoteMeta(path)$ and StripPrefix uses segment-
// bounded regex ^QuoteMeta(matchBase)(?:/(.*))?$ rewriting to restPrefix+"/$1".
func TestBUG_IC_3_PathTypeExactAndStripPrefixBoundaries(t *testing.T) {
	exact := networkingv1.PathTypeExact
	prefix := networkingv1.PathTypePrefix
	ing := networkingv1.Ingress{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:   "default",
			Name:        "paths",
			Annotations: map[string]string{"nvelox.io/strip-prefix": "/api"},
		},
		Spec: networkingv1.IngressSpec{
			Rules: []networkingv1.IngressRule{{
				Host: "app.example.com",
				IngressRuleValue: networkingv1.IngressRuleValue{
					HTTP: &networkingv1.HTTPIngressRuleValue{
						Paths: []networkingv1.HTTPIngressPath{
							{
								Path:     "/v1.0/health",
								PathType: &exact,
								Backend: networkingv1.IngressBackend{
									Service: &networkingv1.IngressServiceBackend{
										Name: "health",
										Port: networkingv1.ServiceBackendPort{Number: 80},
									},
								},
							},
							{
								Path:     "/api",
								PathType: &prefix,
								Backend: networkingv1.IngressBackend{
									Service: &networkingv1.IngressServiceBackend{
										Name: "api",
										Port: networkingv1.ServiceBackendPort{Number: 80},
									},
								},
							},
							{
								Path:     "/apiv2",
								PathType: &prefix,
								Backend: networkingv1.IngressBackend{
									Service: &networkingv1.IngressServiceBackend{
										Name: "apiv2",
										Port: networkingv1.ServiceBackendPort{Number: 80},
									},
								},
							},
						},
					},
				},
			}},
		},
	}

	got, err := Render(Inputs{
		HTTPPort: 8080, HTTPSPort: 8443,
		Ingresses: []networkingv1.Ingress{ing},
	})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	var cfg nveloxConfig
	if err := yaml.Unmarshal(got, &cfg); err != nil {
		t.Fatalf("unmarshal: %v\n%s", err, got)
	}
	routes := cfg.Listeners[0].Routes
	if len(routes) != 3 {
		t.Fatalf("expected 3 routes, got %d:\n%s", len(routes), got)
	}

	// Route 0: PathTypeExact -> ^/v1\.0/health$
	if routes[0].Match.PathPrefix != "" || routes[0].Match.PathRegex != `^/v1\.0/health$` {
		t.Errorf("exact route match mismatch: %+v", routes[0].Match)
	}
	exactRe := regexp.MustCompile(routes[0].Match.PathRegex)
	if !exactRe.MatchString("/v1.0/health") || exactRe.MatchString("/v1X0/health") || exactRe.MatchString("/v1.0/health/extra") {
		t.Errorf("exact regex %q matched wrong paths", routes[0].Match.PathRegex)
	}

	// Route 1: /api with strip-prefix /api -> ^/api(?:/(.*))?$ -> /$1
	if routes[1].Match.PathRegex != `^/api(?:/(.*))?$` || routes[1].Rewrite == nil || routes[1].Rewrite.Path != "/$1" {
		t.Errorf("strip-prefix /api mismatch: match=%+v rewrite=%+v", routes[1].Match, routes[1].Rewrite)
	}
	stripRe := regexp.MustCompile(routes[1].Match.PathRegex)
	if stripRe.MatchString("/apiv2") {
		t.Errorf("strip-prefix regex %q must not match /apiv2", routes[1].Match.PathRegex)
	}
	for _, tc := range []struct{ in, want string }{
		{"/api", "/"},
		{"/api/", "/"},
		{"/api/users/42", "/users/42"},
	} {
		m := stripRe.FindStringSubmatch(tc.in)
		if m == nil {
			t.Fatalf("strip-prefix regex %q failed to match %q", routes[1].Match.PathRegex, tc.in)
		}
		gotPath := strings.ReplaceAll(routes[1].Rewrite.Path, "$1", m[1])
		if gotPath != tc.want {
			t.Errorf("rewrite(%q) = %q, want %q", tc.in, gotPath, tc.want)
		}
	}

	// Route 2: /apiv2 does NOT match strip-prefix /api on a segment boundary -> untouched path_prefix
	if routes[2].Match.PathPrefix != "/apiv2" || routes[2].Match.PathRegex != "" || routes[2].Rewrite != nil {
		t.Errorf("/apiv2 should not be rewritten by strip-prefix /api: %+v", routes[2])
	}
}

// BUG-IC-4: Multiple Ingresses sharing a TLS host with redirect-https=true
// emit only ONE 301 redirect route across the whole render.
func TestBUG_IC_4_RedirectHTTPSDedupedAcrossIngresses(t *testing.T) {
	a := ingress("default", "ing-a",
		[]networkingv1.IngressRule{rule("shared.example.com", pathSpec{"/api", "api", 80})},
		map[string]string{"shared.example.com": "shared-tls"})
	a.Annotations = map[string]string{"nvelox.io/redirect-https": "true"}

	b := ingress("default", "ing-b",
		[]networkingv1.IngressRule{rule("shared.example.com", pathSpec{"/", "web", 80})},
		map[string]string{"shared.example.com": "shared-tls"})
	b.Annotations = map[string]string{"nvelox.io/redirect-https": "true"}

	got, err := Render(Inputs{
		HTTPPort: 8080, HTTPSPort: 8443, TLSCertDir: "/etc/nvelox/tls",
		EnableTLSListeners: true,
		Ingresses:          []networkingv1.Ingress{a, b},
	})
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	if n := strings.Count(string(got), "url: https://${host}${uri}"); n != 1 {
		t.Errorf("expected exactly 1 redirect across 2 Ingresses sharing a TLS host, got %d:\n%s", n, got)
	}
}

func TestRender_BackendTLS(t *testing.T) {
	render := func(ann map[string]string) string {
		i := ingress("default", "secure",
			[]networkingv1.IngressRule{
				rule("secure.example.com", pathSpec{"/", "secure-svc", 8443}),
			}, nil)
		i.Annotations = ann
		got, err := Render(Inputs{
			HTTPPort: 8080, HTTPSPort: 8443,
			Ingresses:         []networkingv1.Ingress{i},
			EndpointAddresses: map[string][]string{"default/secure-svc/8443": {"10.0.0.7:8443"}},
		})
		if err != nil {
			t.Fatalf("Render: %v", err)
		}
		return string(got)
	}
	bName := backendName("default", "secure-svc", 8443)
	plain := `backends:
- name: ` + bName + `
  servers:
  - 10.0.0.7:8443
listeners:
- bind: :8080
  name: k8s-http
  protocol: http
  routes:
  - backend: ` + bName + `
    match:
      host: secure.example.com
      path_prefix: /
`
	for name, ann := range map[string]map[string]string{
		"absent": nil,
		"false":  {"nvelox.io/backend-tls": "false"},
		"yes":    {"nvelox.io/backend-tls": "yes"},
	} {
		if got := render(ann); got != plain {
			t.Errorf("%s: mismatch\n--- want ---\n%s\n--- got ---\n%s", name, plain, got)
		}
	}
	want := strings.Replace(plain, "- name: "+bName, `- backend_tls:
    enabled: true
    insecure: true
  name: `+bName, 1)
	if got := render(map[string]string{"nvelox.io/backend-tls": "true"}); got != want {
		t.Errorf("true: mismatch\n--- want ---\n%s\n--- got ---\n%s", want, got)
	}
}

func TestRender_BackendTLS_OneIngressIsEnough(t *testing.T) {
	// "first" makes the backend, "second" finds it made: the block must
	// be there whichever of the two carries the annotation, and only on
	// the backend they share.
	for _, annotated := range []string{"first", "second"} {
		t.Run(annotated, func(t *testing.T) {
			var ings []networkingv1.Ingress
			for _, name := range []string{"first", "second"} {
				i := ingress("default", name,
					[]networkingv1.IngressRule{
						rule(name+".example.com", pathSpec{"/", "secure-svc", 8443}),
					}, nil)
				if name == annotated {
					i.Annotations = map[string]string{"nvelox.io/backend-tls": "true"}
				}
				ings = append(ings, i)
			}
			ings = append(ings, ingress("default", "third",
				[]networkingv1.IngressRule{
					rule("third.example.com", pathSpec{"/", "plain-svc", 8080}),
				}, nil))
			got, err := Render(Inputs{HTTPPort: 8080, HTTPSPort: 8443, Ingresses: ings})
			if err != nil {
				t.Fatalf("Render: %v", err)
			}
			var cfg nveloxConfig
			if err := yaml.Unmarshal(got, &cfg); err != nil {
				t.Fatal(err)
			}
			if len(cfg.Backends) != 2 {
				t.Fatalf("expected 2 backends, render:\n%s", got)
			}
			for _, b := range cfg.Backends {
				if on := b.BackendTLS != nil && b.BackendTLS.Enabled; on != (b.Name == backendName("default", "secure-svc", 8443)) {
					t.Errorf("backend %s: TLS %v, render:\n%s", b.Name, on, got)
				}
			}
		})
	}
}

func TestRender_BackendTLSVerified(t *testing.T) {
	ing := ingress("default", "verified",
		[]networkingv1.IngressRule{
			rule("app.example.com", pathSpec{"/", "app-svc", 8443}),
		}, nil)
	ing.Annotations = map[string]string{
		"nvelox.io/backend-tls-server-name": "app.example.com",
	}
	bName := backendName("default", "app-svc", 8443)

	// With a CA file configured: emits enabled, ca_cert, server_name, and NO insecure.
	gotWithCA, err := Render(Inputs{
		HTTPPort: 8080, HTTPSPort: 8443,
		BackendCAFile:     "/etc/nvelox/backend-ca/ca.crt",
		Ingresses:         []networkingv1.Ingress{ing},
		EndpointAddresses: map[string][]string{"default/app-svc/8443": {"10.0.0.8:8443"}},
	})
	if err != nil {
		t.Fatalf("Render with CA: %v", err)
	}
	wantWithCA := `backends:
- backend_tls:
    ca_cert: /etc/nvelox/backend-ca/ca.crt
    enabled: true
    server_name: app.example.com
  name: ` + bName + `
  servers:
  - 10.0.0.8:8443
listeners:
- bind: :8080
  name: k8s-http
  protocol: http
  routes:
  - backend: ` + bName + `
    match:
      host: app.example.com
      path_prefix: /
`
	if string(gotWithCA) != wantWithCA {
		t.Errorf("verified with CA mismatch\n--- want ---\n%s\n--- got ---\n%s", wantWithCA, gotWithCA)
	}

	// Without a CA file (empty chart value or broken file dropped by UsableBackendCA):
	// omits ca_cert so nvelox checks system roots, and NEVER falls back to insecure.
	gotNoCA, err := Render(Inputs{
		HTTPPort: 8080, HTTPSPort: 8443,
		Ingresses:         []networkingv1.Ingress{ing},
		EndpointAddresses: map[string][]string{"default/app-svc/8443": {"10.0.0.8:8443"}},
	})
	if err != nil {
		t.Fatalf("Render without CA: %v", err)
	}
	if strings.Contains(string(gotNoCA), "insecure") || strings.Contains(string(gotNoCA), "ca_cert") {
		t.Errorf("verified without CA must omit ca_cert and insecure:\n%s", gotNoCA)
	}
	if !strings.Contains(string(gotNoCA), "server_name: app.example.com") {
		t.Errorf("verified without CA missing server_name:\n%s", gotNoCA)
	}

	// Invalid server name alongside backend-tls: "true" must NOT fall back to insecure.
	ingBad := ingress("default", "badname",
		[]networkingv1.IngressRule{
			rule("bad.example.com", pathSpec{"/", "bad-svc", 8443}),
		}, nil)
	ingBad.Annotations = map[string]string{
		"nvelox.io/backend-tls":             "true",
		"nvelox.io/backend-tls-server-name": "not a valid host/name",
	}
	gotBad, err := Render(Inputs{HTTPPort: 8080, HTTPSPort: 8443, Ingresses: []networkingv1.Ingress{ingBad}})
	if err != nil {
		t.Fatalf("Render bad server name: %v", err)
	}
	if strings.Contains(string(gotBad), "insecure") {
		t.Errorf("invalid backend-tls-server-name must never fall back to insecure:\n%s", gotBad)
	}
	if !strings.Contains(string(gotBad), "enabled: true") {
		t.Errorf("invalid backend-tls-server-name must keep backend_tls enabled:\n%s", gotBad)
	}
}

func TestRender_BackendTLSVerifyWinsOverInsecure(t *testing.T) {
	// Two Ingresses sharing one Service+port where one asks for unchecked backend-tls
	// and the other asks for certificate verification: verification must win in both orders.
	for _, verifiedIngress := range []string{"first", "second"} {
		t.Run(verifiedIngress, func(t *testing.T) {
			var ings []networkingv1.Ingress
			for _, name := range []string{"first", "second"} {
				i := ingress("default", name,
					[]networkingv1.IngressRule{
						rule(name+".example.com", pathSpec{"/", "shared-svc", 8443}),
					}, nil)
				if name == verifiedIngress {
					i.Annotations = map[string]string{"nvelox.io/backend-tls-server-name": "shared.example.com"}
				} else {
					i.Annotations = map[string]string{"nvelox.io/backend-tls": "true"}
				}
				ings = append(ings, i)
			}
			got, err := Render(Inputs{
				HTTPPort: 8080, HTTPSPort: 8443,
				BackendCAFile: "/etc/nvelox/backend-ca/ca.crt",
				Ingresses:     ings,
			})
			if err != nil {
				t.Fatalf("Render: %v", err)
			}
			var cfg nveloxConfig
			if err := yaml.Unmarshal(got, &cfg); err != nil {
				t.Fatal(err)
			}
			if len(cfg.Backends) != 1 || cfg.Backends[0].BackendTLS == nil {
				t.Fatalf("expected 1 backend with backend_tls, got:\n%s", got)
			}
			bt := cfg.Backends[0].BackendTLS
			if !bt.Enabled || bt.Insecure || bt.ServerName != "shared.example.com" || bt.CACert != "/etc/nvelox/backend-ca/ca.crt" {
				t.Errorf("verification did not win: %+v\n%s", bt, got)
			}
		})
	}
}
