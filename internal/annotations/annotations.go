// Package annotations parses nvelox.io/* annotations off an
// Ingress into a typed Spec the translator can act on.
//
// Design:
//   - One Spec struct per Ingress; the translator works with the
//     parsed struct, never with raw annotation strings. Keeps
//     translator code grep-friendly ("ann.RedirectHTTPS" beats
//     ing.Annotations["nvelox.io/redirect-https"] sprinkled
//     everywhere).
//   - Adding a new annotation = one struct field + one parse line
//   - one doc entry. Optimized for the next ten annotations,
//     not the first.
//   - Invalid values are logged + dropped + Event-emitted (TODO).
//     Never block reconcile on a parse error — the rest of the
//     Ingress should still render.
//   - Precedence: annotation > IngressClass parameters (v2) >
//     defaults. We only do "annotation > default" today.
package annotations

import (
	"log/slog"
	"net/netip"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/net/http/httpguts"
	networkingv1 "k8s.io/api/networking/v1"
)

// Prefix is the annotation namespace every key shares. Kept as a
// constant so a future controller-runtime ownership scheme (e.g.,
// `nvelox.example.com/X` for a fork) is a one-line change.
const Prefix = "nvelox.io/"

// Named keys — exported so tests + samples can reference them by
// name without re-typing the prefix.
const (
	KeyRedirectHTTPS        = Prefix + "redirect-https"
	KeyRateLimitPerSecond   = Prefix + "rate-limit-per-second"
	KeyRateLimitPerMinute   = Prefix + "rate-limit-per-minute"
	KeyStickyCookie         = Prefix + "sticky-cookie"
	KeyAllowCIDRs           = Prefix + "allow-cidrs"
	KeyDenyCIDRs            = Prefix + "deny-cidrs"
	KeyStripPrefix          = Prefix + "strip-prefix"
	KeyRequestHeaders       = Prefix + "request-headers"
	KeyResponseHeaders      = Prefix + "response-headers"
	KeyBackendTLS           = Prefix + "backend-tls"
	KeyBackendTLSServerName = Prefix + "backend-tls-server-name"
)

// Spec is the fully-parsed annotation bundle for one Ingress. Every
// field has a zero value that means "annotation absent / default
// behavior" — so a Spec built from an Ingress with no annotations
// behaves identically to "no annotations" in the translator.
type Spec struct {
	// RedirectHTTPS, when true, makes the translator emit a
	// 301 redirect route on the HTTP listener for every host that
	// also has a TLS entry in spec.tls. The HTTPS listener still
	// serves the real backend.
	RedirectHTTPS bool

	// RateLimitPerSecond and RateLimitPerMinute are per-IP request
	// limits. 0 means "not set" (annotation absent or invalid). Both
	// may be set simultaneously — the translator picks the more
	// restrictive in per-second-equivalent terms.
	//
	// Backed by nvelox's listener-level ip_rate_limit (per-listener,
	// per-client-IP). HTTPS host = own listener = isolated limit.
	// HTTP catch-all listener = shared across all HTTP Ingresses,
	// so the most-restrictive annotation wins for the whole listener.
	RateLimitPerSecond int
	RateLimitPerMinute int

	// StickyCookie, when non-empty, names the cookie nvelox uses
	// for session affinity on every backend this Ingress references.
	// Empty = no stickiness.
	//
	// CAVEAT: full effect requires per-pod routing — see #210
	// (EndpointSlices). Today the controller emits one backend
	// entry per Service with the in-cluster DNS name, so kube-proxy
	// picks the pod and nvelox can't pin the affinity. The
	// annotation still renders correctly; it just won't actually
	// stick to a specific pod until EndpointSlices lands.
	StickyCookie string

	// AllowCIDRs / DenyCIDRs are CIDR lists (bare IPv4/IPv6 addresses
	// are normalized to /32 and /128). Nil/empty = no filter unless
	// AllowCIDRsFailClosed is true.
	//
	// AllowCIDRsFailClosed is set to true whenever nvelox.io/allow-cidrs
	// is non-empty and any entry is invalid or zero valid entries remain.
	// The translator emits a fail-closed 403 deny ACL for that Ingress's
	// routes rather than silently failing open to "allow all".
	AllowCIDRs           []string
	AllowCIDRsFailClosed bool
	DenyCIDRs            []string

	// StripPrefix, when non-empty, makes every route this Ingress
	// emits a regex match that strips this prefix before forwarding
	// to the backend. Common pattern: spec.host serves /api/v1 but
	// the backend Service expects to see /. Empty = no rewrite.
	StripPrefix string

	// RequestHeaders / ResponseHeaders are header injections to add
	// to every route this Ingress emits. Annotation value is a
	// multi-line string of "Name: Value" pairs, one per line. Maps
	// to nvelox's route-level headers.{request_add, response_add}.
	// Bad lines (no colon, empty name) are dropped + logged.
	RequestHeaders  map[string]string
	ResponseHeaders map[string]string

	// BackendTLS, when true, makes nvelox connect over TLS to every
	// backend this Ingress references (a program that serves HTTPS
	// itself). The connection is encrypted; whose certificate the
	// backend presents is NOT checked.
	BackendTLS bool

	// BackendTLSServerName, when non-empty, enables verified TLS to
	// every backend this Ingress references and checks that the server
	// certificate matches this DNS name (without insecure mode).
	// BackendTLSVerify is set whenever nvelox.io/backend-tls-server-name
	// is present so a malformed value refuses rather than falling back
	// to unchecked TLS.
	BackendTLSServerName string
	BackendTLSVerify     bool
}

// Parse extracts the Spec from an Ingress's annotations. Invalid
// values are dropped with a warning log; the returned Spec contains
// only the values that parsed successfully.
func Parse(ing *networkingv1.Ingress) Spec {
	if ing == nil {
		return Spec{}
	}
	return ParseAnnotations(ing.Namespace+"/"+ing.Name, ing.Annotations)
}

// ParseAnnotations is the underlying parser. Exposed so external
// callers (e.g., the IngressClass parameters loader reading a
// ConfigMap) can produce the same Spec from the same key shape
// without going through an *Ingress. `id` is just for log
// attribution when a value is invalid.
func ParseAnnotations(id string, a map[string]string) Spec {
	s := Spec{}
	if a == nil {
		return s
	}

	if v, ok := a[KeyRedirectHTTPS]; ok {
		if b, err := strconv.ParseBool(v); err == nil {
			s.RedirectHTTPS = b
		} else {
			logBadValue(id, KeyRedirectHTTPS, v, err)
		}
	}

	s.RateLimitPerSecond = parsePositiveInt(id, KeyRateLimitPerSecond, a)
	s.RateLimitPerMinute = parsePositiveInt(id, KeyRateLimitPerMinute, a)

	if v, ok := a[KeyStickyCookie]; ok {
		if strings.ContainsAny(v, "\r\n\x00") {
			logBadValue(id, KeyStickyCookie, v, errInvalidCookieName)
		} else {
			trimmed := strings.Trim(v, " \t")
			if trimmed != "" {
				if httpguts.ValidHeaderFieldName(trimmed) {
					s.StickyCookie = trimmed
				} else {
					logBadValue(id, KeyStickyCookie, v, errInvalidCookieName)
				}
			}
		}
	}

	allowCIDRs, allowInvalid, allowPresent := parseCIDRList(id, KeyAllowCIDRs, a)
	if allowPresent && (allowInvalid || len(allowCIDRs) == 0) {
		if !allowInvalid {
			logBadValue(id, KeyAllowCIDRs, a[KeyAllowCIDRs], errAllowCIDRsEmpty)
		}
		s.AllowCIDRsFailClosed = true
	} else {
		s.AllowCIDRs = allowCIDRs
	}
	s.DenyCIDRs, _, _ = parseCIDRList(id, KeyDenyCIDRs, a)

	if v, ok := a[KeyStripPrefix]; ok {
		// Must start with "/" — Ingress paths always do, and a
		// non-slash strip-prefix would only ever fail to match.
		// Accept and trim; reject bare-non-slash quietly so it
		// doesn't silently rewrite to garbage.
		trimmed := strings.TrimSpace(v)
		if strings.HasPrefix(trimmed, "/") {
			s.StripPrefix = trimmed
		} else if trimmed != "" {
			logBadValue(id, KeyStripPrefix, v, errStripPrefixNotAbs)
		}
	}

	s.RequestHeaders = parseHeaderList(id, KeyRequestHeaders, a, true)
	s.ResponseHeaders = parseHeaderList(id, KeyResponseHeaders, a, false)

	if v, ok := a[KeyBackendTLS]; ok {
		if b, err := strconv.ParseBool(v); err == nil {
			s.BackendTLS = b
		} else {
			logBadValue(id, KeyBackendTLS, v, err)
		}
	}

	if v, ok := a[KeyBackendTLSServerName]; ok {
		s.BackendTLSVerify = true
		trimmed := strings.TrimSpace(v)
		if validTLSServerName(trimmed) {
			s.BackendTLSServerName = trimmed
		} else {
			logBadValue(id, KeyBackendTLSServerName, v, errInvalidServerName)
		}
	}

	return s
}

var (
	errStripPrefixNotAbs = parseErr("strip-prefix must start with /")
	errInvalidCookieName = parseErr("invalid cookie name")
	errAllowCIDRsEmpty   = parseErr("allow-cidrs has no valid entries; failing closed")
	errHeaderBadName     = parseErr("invalid HTTP header name")
	errHeaderBadValue    = parseErr("invalid HTTP header value")
	errHeaderBlocked     = parseErr("reserved HTTP request header is not allowed")
	errCIDRInvalid       = parseErr("invalid IP address or CIDR")
	errInvalidServerName = parseErr("invalid TLS server name")
)

func validTLSServerName(s string) bool {
	if len(s) == 0 || len(s) > 253 {
		return false
	}
	if _, err := netip.ParseAddr(s); err == nil {
		return false
	}
	for _, label := range strings.Split(s, ".") {
		if len(label) == 0 || len(label) > 63 {
			return false
		}
		if label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-') {
				return false
			}
		}
	}
	return true
}

// isBlockedRequestHeader reports whether a request header name is reserved
// and must not be injected by tenant/Ingress annotations.
func isBlockedRequestHeader(name string) bool {
	lower := strings.ToLower(name)
	if strings.HasPrefix(lower, "x-ngris-") {
		return true
	}
	switch lower {
	case "host", "content-length", "transfer-encoding", "connection", "te", "upgrade":
		return true
	}
	return false
}

// parseHeaderList reads a multi-line "Name: Value" annotation into a
// map. Empty lines, lines without ':', lines with CR/NUL or invalid
// RFC 7230 header names/values, and (when blockReserved is true)
// reserved hop-by-hop / identity headers are dropped + logged.
// Returns nil if every line was invalid or the annotation is absent
// (nil = no headers block emitted by the translator).
func parseHeaderList(ingressID, key string, ann map[string]string, blockReserved bool) map[string]string {
	v, ok := ann[key]
	if !ok {
		return nil
	}
	out := map[string]string{}
	for _, rawLine := range strings.Split(v, "\n") {
		if strings.ContainsAny(rawLine, "\r\x00") {
			logBadValue(ingressID, key, rawLine, errHeaderBadValue)
			continue
		}
		line := strings.Trim(rawLine, " \t")
		if line == "" {
			continue
		}
		idx := strings.IndexByte(line, ':')
		if idx <= 0 {
			logBadValue(ingressID, key, line, errHeaderBadLine)
			continue
		}
		name := strings.Trim(line[:idx], " \t")
		val := strings.Trim(line[idx+1:], " \t")
		if name == "" || strings.ContainsAny(name, "\r\n\x00") || !httpguts.ValidHeaderFieldName(name) {
			logBadValue(ingressID, key, line, errHeaderBadName)
			continue
		}
		if strings.ContainsAny(val, "\r\n\x00") || !httpguts.ValidHeaderFieldValue(val) {
			logBadValue(ingressID, key, line, errHeaderBadValue)
			continue
		}
		if blockReserved && isBlockedRequestHeader(name) {
			logBadValue(ingressID, key, line, errHeaderBlocked)
			continue
		}
		out[name] = val
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

var errHeaderBadLine = parseErr("expected 'Name: Value' per line")

// Merge stacks IngressClass-level defaults under per-Ingress
// annotations. The per-Ingress Spec wins for any field it sets;
// the defaults fill in everything else.
//
// Semantics per field (chosen to surprise least):
//   - RedirectHTTPS, BackendTLS — currently ignored from defaults. Our parser
//     can't distinguish "annotation absent" from
//     "annotation=false", so a default of true
//     can't be safely overridden by an Ingress
//     that wants false. Documented limitation;
//     lift once we track presence separately.
//   - RateLimitPer*  — non-zero per-Ingress wins; else default.
//   - StickyCookie   — non-empty per-Ingress wins; else default.
//   - StripPrefix    — non-empty per-Ingress wins; else default.
//   - AllowCIDRs/DenyCIDRs — UNION (defaults + per-Ingress, deduped
//     via the translator's existing collection map).
//   - Request/ResponseHeaders — defaults first, per-Ingress overrides
//     same-named keys. Different keys merge.
func Merge(defaults, override Spec) Spec {
	out := override

	if out.RateLimitPerSecond == 0 {
		out.RateLimitPerSecond = defaults.RateLimitPerSecond
	}
	if out.RateLimitPerMinute == 0 {
		out.RateLimitPerMinute = defaults.RateLimitPerMinute
	}
	if out.StickyCookie == "" {
		out.StickyCookie = defaults.StickyCookie
	}
	if out.StripPrefix == "" {
		out.StripPrefix = defaults.StripPrefix
	}
	if !out.BackendTLSVerify && defaults.BackendTLSVerify {
		out.BackendTLSVerify = true
		out.BackendTLSServerName = defaults.BackendTLSServerName
	}
	if defaults.AllowCIDRsFailClosed || override.AllowCIDRsFailClosed {
		out.AllowCIDRsFailClosed = true
		out.AllowCIDRs = nil
	} else {
		out.AllowCIDRs = mergeCIDRs(defaults.AllowCIDRs, override.AllowCIDRs)
	}
	out.DenyCIDRs = mergeCIDRs(defaults.DenyCIDRs, override.DenyCIDRs)
	out.RequestHeaders = mergeHeaders(defaults.RequestHeaders, override.RequestHeaders)
	out.ResponseHeaders = mergeHeaders(defaults.ResponseHeaders, override.ResponseHeaders)
	return out
}

func mergeCIDRs(defaults, override []string) []string {
	if len(defaults) == 0 {
		return override
	}
	if len(override) == 0 {
		return defaults
	}
	seen := make(map[string]struct{}, len(defaults)+len(override))
	out := make([]string, 0, len(defaults)+len(override))
	for _, c := range append(defaults, override...) {
		if _, ok := seen[c]; ok {
			continue
		}
		seen[c] = struct{}{}
		out = append(out, c)
	}
	return out
}

func mergeHeaders(defaults, override map[string]string) map[string]string {
	if len(defaults) == 0 {
		return override
	}
	if len(override) == 0 {
		return defaults
	}
	out := make(map[string]string, len(defaults)+len(override))
	for k, v := range defaults {
		out[k] = v
	}
	for k, v := range override {
		out[k] = v // override wins on same key
	}
	return out
}

// parseCIDRList reads a comma-separated CIDR/IP annotation and returns
// the validated, normalized CIDRs (bare IPv4 -> /32, bare IPv6 -> /128),
// whether any non-empty entry failed validation, and whether the annotation
// was present with a non-empty value.
func parseCIDRList(ingressID, key string, ann map[string]string) (cidrs []string, hasInvalid bool, presentNonEmpty bool) {
	v, ok := ann[key]
	if !ok {
		return nil, false, false
	}
	if strings.TrimSpace(v) == "" {
		return nil, false, false
	}
	presentNonEmpty = true
	var out []string
	for _, raw := range strings.Split(v, ",") {
		entry := strings.TrimSpace(raw)
		if entry == "" {
			continue
		}
		if p, err := netip.ParsePrefix(entry); err == nil {
			out = append(out, p.Masked().String())
			continue
		}
		if addr, err := netip.ParseAddr(entry); err == nil && addr.Zone() == "" {
			if addr.Is4() {
				out = append(out, netip.PrefixFrom(addr, 32).String())
			} else {
				out = append(out, netip.PrefixFrom(addr, 128).String())
			}
			continue
		}
		hasInvalid = true
		logBadValue(ingressID, key, entry, errCIDRInvalid)
	}
	if len(out) == 0 {
		return nil, hasInvalid, presentNonEmpty
	}
	return out, hasInvalid, presentNonEmpty
}

// parsePositiveInt reads an annotation, returns 0 when absent /
// invalid / non-positive. Zero means "annotation off" everywhere in
// the codebase, so negative or zero values from the user collapse
// to "no limit" with a log so the typo is visible.
func parsePositiveInt(ingressID, key string, ann map[string]string) int {
	v, ok := ann[key]
	if !ok {
		return 0
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		logBadValue(ingressID, key, v, err)
		return 0
	}
	if n <= 0 {
		logBadValue(ingressID, key, v, errInvalidPositive)
		return 0
	}
	return n
}

var errInvalidPositive = parseErr("expected positive integer")

type parseErr string

func (e parseErr) Error() string { return string(e) }

// badValueDedupe records (ingressID, annotation key, raw value) triples
// we've already warned about, so reconcile churn (an Ingress can be
// re-parsed dozens of times per minute when EndpointSlices flip)
// doesn't multiply each bad-value into thousands of identical log
// lines. When the operator fixes the typo, the triple changes and
// the next bad value (if any) logs once.
//
// Memory is bounded by ingress-count × annotation-keys × distinct-
// bad-values; realistic ceiling is small (hundreds). No eviction —
// the cost is negligible vs the centralized-logging spam this prevents.
var (
	badValueDedupeMu sync.Mutex
	badValueDedupe   = map[string]struct{}{}
)

func logBadValue(ingressID, key, value string, err error) {
	dedupeKey := ingressID + "|" + key + "|" + value
	badValueDedupeMu.Lock()
	_, seen := badValueDedupe[dedupeKey]
	if !seen {
		badValueDedupe[dedupeKey] = struct{}{}
	}
	badValueDedupeMu.Unlock()
	if seen {
		return
	}
	slog.Warn("ignoring invalid annotation value",
		"ingress", ingressID,
		"annotation", key,
		"value", value,
		"err", err.Error(),
	)
}
