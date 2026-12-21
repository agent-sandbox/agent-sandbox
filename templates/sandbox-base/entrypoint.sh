#!/bin/sh
#
# Copyright 2025 The https://github.com/agent-sandbox/agent-sandbox Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.
#
# Starts envd. Without arguments envd replaces this script and receives the
# container's stop signal directly; with arguments envd runs in the background
# and the arguments run as the main process.

set -eu

ENVD_BIN="${ENVD_BIN:-/usr/bin/envd}"
ENVD_PORT="${ENVD_PORT:-49983}"
ENVD_LOG_FILE="${ENVD_LOG_FILE:--}"
ENVD_EXTRA_ARGS="${ENVD_EXTRA_ARGS:-}"

if [ ! -x "${ENVD_BIN}" ]; then
    echo "entrypoint: envd binary not found or not executable at ${ENVD_BIN}" >&2
    exit 127
fi

if [ "${ENVD_LOG_FILE}" != "-" ]; then
    mkdir -p "$(dirname "${ENVD_LOG_FILE}")"
    exec 3>>"${ENVD_LOG_FILE}"
else
    exec 3>&1
fi

# Workerlet sets ENVD_EXTRA_ARGS=-isnotfc (sandboxEnv). Outside Workerlet, e.g.
# plain `docker run`, set it yourself, or envd polls Firecracker MMDS.
if [ "$#" -eq 0 ]; then
    echo "entrypoint: exec envd on port ${ENVD_PORT}" >&2
    # shellcheck disable=SC2086
    exec "${ENVD_BIN}" -port "${ENVD_PORT}" ${ENVD_EXTRA_ARGS} >&3 2>&3 3>&-
fi

# shellcheck disable=SC2086
"${ENVD_BIN}" -port "${ENVD_PORT}" ${ENVD_EXTRA_ARGS} >&3 2>&3 3>&- &
echo "entrypoint: started envd (pid=$!) on port ${ENVD_PORT}" >&2

# Forward stop signals to the user command and wait until it has really exited;
# envd is killed when the container stops.
USER_PID=""
forward_signal() {
    kill -s "$1" "${USER_PID}" 2>/dev/null || true
}
trap 'forward_signal TERM' TERM
trap 'forward_signal INT' INT
trap 'forward_signal HUP' HUP

"$@" 3>&- &
USER_PID=$!
echo "entrypoint: started user command (pid=${USER_PID}): $*" >&2

set +e
while :; do
    wait "${USER_PID}"
    rc=$?
    # wait returns early when a trapped signal arrives; keep waiting while it runs.
    kill -0 "${USER_PID}" 2>/dev/null || break
done
exit "${rc}"
