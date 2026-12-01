#!/usr/bin/env bash
# Copyright 2026 The Wardyn Authors
# SPDX-License-Identifier: Apache-2.0
# shellcheck shell=bash
#
# scripts/lib/kind-qual-result.sh: how the hosted qualification job (lane-check.yml, sandbox-qual) turns the exit code of
# scripts/kind-agent-sandbox-qual.sh and the RESULT file of its evidence bundle into the job's result. Sourced; it runs nothing
# by itself.
#
# qual_verdict <exit code> <evidence dir>: prints one line and returns 0 or 1. Only two pairs pass, each read from both
# sources: exit 0 with RESULT PASS, and exit 3 with RESULT KATA-UNAVAILABLE. Any other code, a RESULT that does not match its
# code, a missing RESULT and a missing evidence directory fail.
qual_verdict() {
  local rc="${1:-}" dir="${2:-}" res
  if [[ ! -d "${dir}" ]]; then echo "FAIL the evidence directory ${dir} is missing (exit '${rc:-none}')"; return 1; fi
  if [[ ! -s "${dir}/RESULT" ]]; then echo "FAIL ${dir}/RESULT is missing or empty (exit '${rc:-none}')"; return 1; fi
  res="$(cat "${dir}/RESULT")"
  case "${rc}:${res}" in
    0:PASS) echo "PASS"; return 0 ;;
    3:KATA-UNAVAILABLE) echo "KATA-UNAVAILABLE"; return 0 ;;
  esac
  echo "FAIL exit '${rc:-none}' with RESULT '${res}'"; return 1
}
