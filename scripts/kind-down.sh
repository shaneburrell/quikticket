#!/usr/bin/env bash
# kind-down.sh — tear down the local validation cluster (images stay cached).
set -euo pipefail
export PATH="$HOME/.local/bin:$PATH"
CLUSTER=${CLUSTER:-quikticket}
sg docker -c "kind delete cluster --name $CLUSTER"
echo "kind-down: cluster $CLUSTER deleted"
