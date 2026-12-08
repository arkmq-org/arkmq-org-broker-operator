#!/bin/bash
# Signal the operator to reconcile on broker lifecycle events.
#
# Watched log codes (from org.apache.activemq.artemis.core.server):
#   AMQ221007  - Server is now active            (startup)
#   AMQ221087  - Configuration reload completed  (Artemis 2.54+, ARTEMIS-6099)
#
# Runs as a native sidecar (init container with restartPolicy: Always).
# Kubelet restarts the container on exit with backoff.
# Exits non-zero when the annotation patch fails so the kubelet
# restarts with CrashLoopBackOff; the restart re-reads the log from
# the start (-n +1), re-delivering any event whose signal was lost.

PATCH_URL="https://${KUBERNETES_SERVICE_HOST}:${KUBERNETES_SERVICE_PORT}/api/v1/namespaces/${POD_NAMESPACE}/pods/${POD_NAME}"
TOKEN_PATH=/var/run/secrets/kubernetes.io/serviceaccount/token
CA_CERT=/var/run/secrets/kubernetes.io/serviceaccount/ca.crt

trap 'killall -TERM tail > /dev/null 2>&1; exit 0' SIGTERM SIGINT
trap 'killall -TERM tail > /dev/null 2>&1' EXIT

signal_reconcile() {
  curl -sf --connect-timeout 2 --max-time 5 --cacert "$CA_CERT" -X PATCH \
    -H "Authorization: Bearer $(cat "$TOKEN_PATH")" \
    -H "Content-Type: application/merge-patch+json" \
    -d '{"metadata":{"annotations":{"broker.arkmq.org/request-reconcile":"'"$(cat /proc/sys/kernel/random/uuid)"'"}}}' \
    "$PATCH_URL" > /dev/null
}

# Process substitution keeps the while-read in the main shell so
# exit propagates — a pipeline subshell would swallow it.
while IFS= read -r _; do
  if ! signal_reconcile; then
    exit 1
  fi
done < <(tail -F -q -n +1 "$RELOAD_LOG_PATH" "${RELOAD_LOG_PATH}.1" 2>/dev/null \
         | grep -E --line-buffered 'AMQ221007|AMQ221087')

# tail -F runs indefinitely; reaching here means the pipeline died
exit 1
