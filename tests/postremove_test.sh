#!/usr/bin/env bash
set -euo pipefail
shopt -s inherit_errexit

set_up() {
  source ./scripts/postremove.sh
}

test_postremove_help_short() {
  local output
  output="$(main -h)"
  assert_contains "Post-removal cleanup and systemd daemon reload for bro" "${output}"
}

test_postremove_help_long() {
  local output
  output="$(main --help)"
  assert_contains "Post-removal cleanup and systemd daemon reload for bro" "${output}"
}

test_postremove_invalid_arg() {
  local exit_code
  set +e
  (
    main invalid-action
  ) >/dev/null 2>&1
  exit_code=$?
  set -e
  assert_equals "1" "${exit_code}"
}

test_postremove_die_default() {
  local exit_code
  set +e
  (
    die
  ) >/dev/null 2>&1
  exit_code=$?
  set -e
  assert_equals "1" "${exit_code}"
}

test_postremove_trace() {
  local non_existent_dir
  non_existent_dir="$(mktemp -d)"
  rm -rf "${non_existent_dir}"
  (
    SYSTEMD_RUN_DIR="${non_existent_dir}" TRACE=1 main 0
  )
  assert_successful_code
}

test_postremove_without_systemd() {
  local non_existent_dir
  non_existent_dir="$(mktemp -d)"
  rm -rf "${non_existent_dir}"
  (
    SYSTEMD_RUN_DIR="${non_existent_dir}" main remove
  )
  assert_successful_code
}

test_postremove_with_systemd() {
  local tmp_run
  local log
  tmp_run="$(mktemp -d)"
  log="$(mktemp)"
  (
    systemctl() {
      printf '%s\n' "$*" >>"${log}"
      return 0
    }
    SYSTEMD_RUN_DIR="${tmp_run}" main remove
    systemctl >/dev/null
  )
  assert_successful_code
  assert_file_contains "${log}" "daemon-reload"
  assert_file_contains "${log}" "reset-failed bro-full.service bro-full.timer"
  rm -rf "${tmp_run}" "${log}"
}

test_postremove_ignores_environment_path_overrides() {
  local sentinel
  sentinel="$(mktemp -d)"
  (
    export CONFIG_DIR="${sentinel}"
    export DOC_DIR="${sentinel}"
    export SERVICE_FILE="${sentinel}/keep"
    export TIMER_FILE="${sentinel}/keep"
    export MODULES_FILE="${sentinel}/keep"
    export RUN_DIR="${sentinel}"
    source ./scripts/postremove.sh
    assert_equals "/etc/bro" "${CONFIG_DIR}"
    assert_equals "/usr/share/doc/bro" "${DOC_DIR}"
    assert_equals "/etc/systemd/system/bro-full.service" "${SERVICE_FILE}"
    assert_equals "/etc/systemd/system/bro-full.timer" "${TIMER_FILE}"
    assert_equals "/etc/modules-load.d/lvm-snapshot.conf" "${MODULES_FILE}"
    assert_equals "/run/bro" "${RUN_DIR}"
  )
  assert_directory_exists "${sentinel}"
  rm -rf "${sentinel}"
}

test_postremove_purge_order() {
  local tmp_run
  local log
  tmp_run="$(mktemp -d)"
  log="$(mktemp)"

  (
    path_state() {
      printf "yes"
    }
    rm() {
      test $# -eq 0 && return 0
      printf 'rm %s\n' "$*" >>"${log}"
      return 0
    }
    systemctl() {
      test $# -eq 0 && return 0
      printf 'systemctl %s\n' "$*" >>"${log}"
      return 0
    }
    SYSTEMD_RUN_DIR="${tmp_run}" main purge
    path_state >/dev/null
    rm >/dev/null
    systemctl >/dev/null
  )
  assert_successful_code

  local expected
  expected="rm -rf -- /etc/bro
rm -rf -- /usr/share/doc/bro
rm -f -- /etc/systemd/system/bro-full.service
rm -f -- /etc/systemd/system/bro-full.timer
rm -f -- /etc/modules-load.d/lvm-snapshot.conf
rm -rf -- /run/bro
systemctl daemon-reload
systemctl reset-failed bro-full.service bro-full.timer"
  local actual
  actual="$(grep -v '^$' "${log}")"
  assert_equals "${expected}" "${actual}"

  rm -rf "${tmp_run}" "${log}"
}

test_postremove_purge_skips_missing_paths() {
  local tmp_run
  local log
  tmp_run="$(mktemp -d)"
  log="$(mktemp)"

  (
    path_state() {
      printf "no"
    }
    rm() {
      test $# -eq 0 && return 0
      printf 'rm %s\n' "$*" >>"${log}"
      return 0
    }
    systemctl() {
      test $# -eq 0 && return 0
      printf 'systemctl %s\n' "$*" >>"${log}"
      return 0
    }
    SYSTEMD_RUN_DIR="${tmp_run}" main purge
    path_state >/dev/null
    rm >/dev/null
    systemctl >/dev/null
  )
  assert_successful_code
  assert_file_not_contains "${log}" "rm "
  assert_file_contains "${log}" "systemctl daemon-reload"

  rm -rf "${tmp_run}" "${log}"
}

test_postremove_remove_helpers_handle_real_paths_and_broken_symlinks() {
  local tmp_dir
  tmp_dir="$(mktemp -d)"
  local target_dir="${tmp_dir}/cfg"
  local target_file="${tmp_dir}/unit.service"
  local broken_link="${tmp_dir}/broken.service"

  mkdir -p "${target_dir}"
  touch "${target_dir}/config.json" "${target_file}"
  ln -s "${tmp_dir}/nonexistent" "${broken_link}"

  remove_directory "${target_dir}"
  remove_file "${target_file}"
  remove_file "${broken_link}"

  assert_file_not_exists "${target_dir}"
  assert_file_not_exists "${target_file}"
  if test -L "${broken_link}"; then
    fail "expected broken symlink to be removed"
  fi

  rm -rf "${tmp_dir}"
}

test_postremove_purge_warns_when_removals_fail() {
  local tmp_run
  local output
  local expected
  tmp_run="$(mktemp -d)"

  expected="Warning: /etc/bro could not be removed
Warning: /usr/share/doc/bro could not be removed
Warning: /etc/systemd/system/bro-full.service could not be removed
Warning: /etc/systemd/system/bro-full.timer could not be removed
Warning: /etc/modules-load.d/lvm-snapshot.conf could not be removed
Warning: /run/bro could not be removed
Warning: systemd could not reload its units"

  output="$(
    path_state() {
      printf "yes"
    }
    rm() {
      case "${1:-}" in
      "")
        return 0
        ;;
      *)
        return 1
        ;;
      esac
    }
    systemctl() {
      case "${1:-}" in
      daemon-reload)
        return 1
        ;;
      *)
        return 0
        ;;
      esac
    }
    SYSTEMD_RUN_DIR="${tmp_run}" main purge 2>&1
    path_state >/dev/null
    rm >/dev/null
    systemctl >/dev/null
  )"
  assert_equals "${expected}" "${output}"

  rm -rf "${tmp_run}"
}

test_postremove_actions() {
  local non_existent_dir
  non_existent_dir="$(mktemp -d)"
  rm -rf "${non_existent_dir}"
  (
    SYSTEMD_RUN_DIR="${non_existent_dir}" main 0
    SYSTEMD_RUN_DIR="${non_existent_dir}" main 1
    SYSTEMD_RUN_DIR="${non_existent_dir}" main ""
    SYSTEMD_RUN_DIR="${non_existent_dir}" main upgrade
    SYSTEMD_RUN_DIR="${non_existent_dir}" main failed-upgrade
    SYSTEMD_RUN_DIR="${non_existent_dir}" main abort-install
    SYSTEMD_RUN_DIR="${non_existent_dir}" main abort-upgrade
    SYSTEMD_RUN_DIR="${non_existent_dir}" main disappear
  )
  assert_successful_code
}

test_postremove_warns_when_reload_fails() {
  local tmp_run
  local output
  tmp_run="$(mktemp -d)"
  output="$(
    systemctl() {
      case "${1:-}" in
      daemon-reload)
        return 1
        ;;
      *)
        return 0
        ;;
      esac
    }
    SYSTEMD_RUN_DIR="${tmp_run}" main remove 2>&1
    systemctl >/dev/null
  )"
  assert_equals "Warning: systemd could not reload its units" "${output}"
  rm -rf "${tmp_run}"
}

test_postremove_entrypoint_execution() {
  local output
  output="$(
    export BASH_SOURCE_OVERRIDE="./scripts/postremove.sh"
    source ./scripts/postremove.sh --help
  )"
  assert_contains "Post-removal cleanup and systemd daemon reload for bro" "${output}"
}
