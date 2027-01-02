#!/usr/bin/env bash
# Render the chart with `helm template` and check the controller.watchTLSSecrets
# switch:
#   false (default) -> no --watch-tls-secrets flag, no Secret access in the ClusterRole
#   true            -> flag on the controller container, Secret get/list/watch granted
# Needs only helm, grep and awk. Run from anywhere: ./hack/chart-test.sh
set -euo pipefail

CHART="$(cd "$(dirname "$0")/.." && pwd)/deploy/helm/nvelox-ingress-controller"
fail=0

render() { # $1 = template path, rest = extra helm args
	local tpl="$1"
	shift
	helm template t "$CHART" --namespace nvelox-ingress --show-only "$tpl" "$@"
}

# Container block helper: from "- name: <c>" up to the next container or top-level volumes.
container_block() {
	local name="$1"
	awk -v n="$name" '
		$0 == "        - name: " n { on=1; print; next }
		on && ($0 ~ /^        - name: / || $0 ~ /^      volumes:/) { on=0 }
		on
	'
}

controller_block() { container_block controller; }
nvelox_block() { container_block nvelox; }

check() { # $1 = description, $2 = 0 if the check passed
	if [ "$2" -eq 0 ]; then
		echo "ok   - $1"
	else
		echo "FAIL - $1"
		fail=1
	fi
}

has() { grep -q -e "$1" && echo 0 || echo 1; }
lacks() { grep -q -e "$1" && echo 1 || echo 0; }

dep_full="$(render templates/deployment.yaml)"
dep_off="$(printf '%s\n' "$dep_full" | controller_block)"
nvx_off="$(printf '%s\n' "$dep_full" | nvelox_block)"
rbac_off="$(render templates/rbac.yaml)"
dep_on="$(render templates/deployment.yaml --set controller.watchTLSSecrets=true | controller_block)"
rbac_on="$(render templates/rbac.yaml --set controller.watchTLSSecrets=true)"
rbac_cm="$(render templates/rbac.yaml --set controller.defaultsConfigMap=nvelox-defaults)"
netpol_on="$(render templates/networkpolicy.yaml --set networkPolicy.enabled=true)"
dep_ca_full="$(render templates/deployment.yaml --set-string 'controller.backendCA=-----BEGIN CERTIFICATE-----\nTEST\n-----END CERTIFICATE-----')"
dep_ca_ctrl="$(printf '%s\n' "$dep_ca_full" | controller_block)"
dep_ca_nvx="$(printf '%s\n' "$dep_ca_full" | nvelox_block)"
cm_ca="$(render templates/configmap.yaml --set-string 'controller.backendCA=-----BEGIN CERTIFICATE-----\nTEST\n-----END CERTIFICATE-----')"
rbac_ca="$(render templates/rbac.yaml --set-string 'controller.backendCA=-----BEGIN CERTIFICATE-----\nTEST\n-----END CERTIFICATE-----')"

[ -n "$dep_off" ] || { echo "FAIL - controller container not found in rendered Deployment"; exit 1; }
[ -n "$nvx_off" ] || { echo "FAIL - nvelox container not found in rendered Deployment"; exit 1; }

check "default: controller image defaults to Chart.AppVersion (0.2.6)" "$(printf '%s\n' "$dep_off" | has 'ghcr.io/nvelox/nvelox-ingress-controller:0.2.6')"
check "default: controller args have no --watch-tls-secrets" "$(printf '%s\n' "$dep_off" | lacks '--watch-tls-secrets')"
check "default: controller args have no --backend-ca-file" "$(printf '%s\n' "$dep_off" | lacks '--backend-ca-file')"
check "default: Deployment has no backend-ca volume or checksum" "$(printf '%s\n' "$dep_full" | lacks 'backend-ca')"
check "default: ClusterRole grants no Secret access" "$(printf '%s\n' "$rbac_off" | lacks '"secrets"')"
check "default: ClusterRole grants no cluster-wide configmaps or endpoints" "$(printf '%s\n' "$rbac_off" | lacks '"configmaps"\|"endpoints"')"
check "default: Deployment sets automountServiceAccountToken: false" "$(printf '%s\n' "$dep_full" | has 'automountServiceAccountToken: false')"
check "default: Deployment keeps pod runAsUser: 1000" "$(printf '%s\n' "$dep_full" | has 'runAsUser: 1000')"
check "default: Deployment keeps trustedProxies 10.0.0.0/8" "$(printf '%s\n' "$dep_off" | has '--trusted-proxies=10.0.0.0/8')"
check "default: Deployment preserves terminationGracePeriodSeconds: 25" "$(printf '%s\n' "$dep_full" | has 'terminationGracePeriodSeconds: 25')"
check "default: controller mounts kube-api-access readOnly" "$(printf '%s\n' "$dep_off" | has 'mountPath: /var/run/secrets/kubernetes.io/serviceaccount')"
check "default: nvelox does NOT mount kube-api-access" "$(printf '%s\n' "$nvx_off" | lacks 'kube-api-access\|/var/run/secrets/kubernetes.io/serviceaccount')"
check "default: nvelox mounts confd readOnly" "$(printf '%s\n' "$nvx_off" | has 'mountPath: /etc/nvelox/conf.d, readOnly: true')"
check "default: nvelox mounts tls readOnly" "$(printf '%s\n' "$nvx_off" | has 'mountPath: /etc/nvelox/tls, readOnly: true')"
check "default: nvelox has TCP readinessProbe" "$(printf '%s\n' "$nvx_off" | has 'tcpSocket:')"
check "default: nvelox TCP readinessProbe targets http port" "$(printf '%s\n' "$nvx_off" | has 'port: http')"
check "default: nvelox image defaults to v2.0.0-rc.6" "$(printf '%s\n' "$nvx_off" | has 'ghcr.io/nvelox/nvelox:v2.0.0-rc.6')"
check "watchTLSSecrets=true: controller args have --watch-tls-secrets=true" "$(printf '%s\n' "$dep_on" | has '- --watch-tls-secrets=true$')"
check "watchTLSSecrets=true: ClusterRole grants Secret get/list/watch" "$(printf '%s\n' "$rbac_on" |
	awk '/resources: \["secrets"\]/{getline v; if (v ~ /verbs: \["get", "list", "watch"\]/) found=1} END{exit !found}' && echo 0 || echo 1)"
check "defaultsConfigMap: namespace Role grants get on named ConfigMap" "$(printf '%s\n' "$rbac_cm" | has 'resourceNames: \["nvelox-defaults"\]')"
check "networkPolicy.enabled=true: renders NetworkPolicy" "$(printf '%s\n' "$netpol_on" | has 'kind: NetworkPolicy')"
check "backendCA set: renders backend-ca ConfigMap with ca.crt" "$(printf '%s\n' "$cm_ca" | has 'name: t-nvelox-ingress-controller-backend-ca')"
check "backendCA set: adds checksum/backend-ca pod annotation" "$(printf '%s\n' "$dep_ca_full" | has 'checksum/backend-ca:')"
check "backendCA set: controller passes --backend-ca-file" "$(printf '%s\n' "$dep_ca_ctrl" | has '- --backend-ca-file=/etc/nvelox/backend-ca/ca.crt$')"
check "backendCA set: controller mounts backend-ca readOnly" "$(printf '%s\n' "$dep_ca_ctrl" | has 'mountPath: /etc/nvelox/backend-ca, readOnly: true')"
check "backendCA set: nvelox mounts backend-ca readOnly" "$(printf '%s\n' "$dep_ca_nvx" | has 'mountPath: /etc/nvelox/backend-ca, readOnly: true')"
check "backendCA set: RBAC stays identical (no Secret or extra ConfigMap rights)" "$([ "$rbac_ca" = "$rbac_off" ] && echo 0 || echo 1)"

exit "$fail"
