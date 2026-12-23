#!/bin/bash

# Agent Computer Installation Script
# This script installs agentcomputer as a systemd service running under a dedicated user

set -e

# Colors for output
RED='\033[0;31m'
GREEN='\033[0;32m'
YELLOW='\033[1;33m'
NC='\033[0m' # No Color

# Configuration
SERVICE_NAME="agentcomputer"
INSTALL_DIR="/usr/local/bin"
# Empty until layout selection so sourced tests can redirect INSTALL_DIR too.
CONFINE_DIR=""
CONFIG_DIR="/etc/agentcomputer"
LOG_DIR="/var/log/agentcomputer"
INSTALL_LOG_PATH="/var/log/agentcomputer-install.log"
SYSTEMD_DIR="/etc/systemd/system"
ADMIN_SYSTEMD_DIR="/etc/systemd/system"
NATIVE_INSTALL_DIR="/usr/bin"
NATIVE_CONFINE_DIR="/usr/libexec/agentcomputer"
NATIVE_SYSTEMD_DIR="/usr/lib/systemd/system"
NATIVE_LAYOUT=0
LOGROTATE_DIR="/etc/logrotate.d"
SUDOERS_DIR="/etc/sudoers.d"
SUDOERS_FILE="${SUDOERS_DIR}/${SERVICE_NAME}"
SERVICE_USER="agentcomputer"
SERVICE_GROUP="agentcomputer"
# Docker images create the same agentcomputer UID:GID so the bind-mounted workspace
# stays writable from both the container and the host service.
SERVICE_UID=2000
SERVICE_GID=2000
HOME_DIR="/home/agentcomputer"
WORKSPACE="${HOME_DIR}/workspace"
DOWNLOADS_DIR="${WORKSPACE}/downloads"

# Swap is sized from host memory and created only when the host has none;
# swappiness is fixed at 100. Both are set up only for docker mode.
# No environment overrides: tests source this script and redirect these paths.
SWAP_DIR="/var/lib/agentcomputer"
SWAP_FILE="${SWAP_DIR}/swapfile"
SWAP_OWNER_FILE="${SWAP_DIR}/.swapfile.agentcomputer"
COMPUTER_STATE_DIR="${SWAP_DIR}/computer"
EXECUTION_SPECS_DIR="${SWAP_DIR}/execution-specs"
EXECUTION_STATE_DIR="${EXECUTION_SPECS_DIR}/state"
EXECUTION_RUNTIME_DIR="${EXECUTION_SPECS_DIR}/runtime"
DATA_DIR="${SWAP_DIR}/data"
DATABASE_PATH="${DATA_DIR}/agentcomputer.db"
KEY_PATH="${CONFIG_DIR}/secrets.key"
# Set only from pre-install evidence, never from missing DB/key alone.
FRESH_STORAGE_INSTALL=0
EXISTING_UNIT=0
UNIT_DEFAULT_DATABASE=0
UNIT_DEFAULT_KEY=0
PROC_SWAPS_FILE="/proc/swaps"
PROC_MEMINFO_FILE="/proc/meminfo"
FSTAB_FILE="/etc/fstab"
SYSCTL_DIR="/etc/sysctl.d"
SYSCTL_CONF_FILE="/etc/sysctl.conf"
SWAPPINESS_FILE="${SYSCTL_DIR}/90-agentcomputer-swap.conf"
SWAP_OWNER_TAG="# Managed by Agent Computer install.sh: swap v1"
SWAPPINESS_OWNER_TAG="# Managed by Agent Computer install.sh: swappiness v1"
SWAP_MIN_MB=1024
SWAP_MAX_MB=8192
SWAP_SIZE_MB=""
SWAPPINESS=100

# Docker mode is opt-in: an existing Docker installation is never modified,
# and a run without a terminal installs nothing unless --yes is given.
ASSUME_YES=0
SKIP_DOCKER=0
# Verbose step output is opt-in; the default run only shows results, warnings
# that need action, and errors. Everything is recorded in the install log.
DEBUG=0
INSTALL_LOG=""
# --no-init-storage: install for cloud image distribution. Storage (database,
# master key, token) is initialized once on the first service start of each
# instance, authorized by the init.pending marker staged here.
DEFER_STORAGE_INIT=0
DOCKER_IMAGE=""
DOCKER_READY=0
# Set when the user chose docker mode (or Docker is already available).
DOCKER_CHOSEN=0
# Set when choosing docker mode already covered the image download.
DOCKER_CONSENTED=0
# Result of the last choose_option call: 1 or 2.
CHOICE=2
# Output of docker --version when Docker is installed, else empty.
DOCKER_VERSION=""
# Local image availability for the installer's optional predownload and host checks.
DOCKER_IMAGE_PRESENT=0
# Empty until a host fact rules docker mode out; shown in the mode summary.
DOCKER_BLOCKER=""
# Cleared when the kernel or cgroup mode already rules memory reclaim out.
RECLAIM_EXPECTED=1
CGROUP_ROOT="/sys/fs/cgroup"
PROC_ROOT="/proc"
DOCKER_MIRROR="https://mirrors.aliyun.com/docker-ce/linux"
OS_RELEASE_FILE="/etc/os-release"
APT_DOCKER_KEY="/etc/apt/keyrings/docker.gpg"
APT_DOCKER_LIST="/etc/apt/sources.list.d/docker.list"
DNF_DOCKER_REPO="/etc/yum.repos.d/docker-ce.repo"
PLATFORM_ID=""
PLATFORM_VERSION=""
PLATFORM_CODENAME=""
PACKAGE_MANAGER=""
DOCKER_KIND=""
DOCKER_ARG1=""
DOCKER_ARG2=""

install_timestamp() {
    date '+%Y-%m-%d %H:%M:%S' 2>/dev/null || printf '%s' '-'
}

log_line() {
    [[ -n $INSTALL_LOG ]] || return 0
    { printf '%s %s\n' "$(install_timestamp)" "$1" >> "$INSTALL_LOG"; } 2>/dev/null || true
}

trusted_log_parent() (
    local parent=$1 mode
    unset CDPATH
    cd -P -- "$parent" && [[ $(pwd -P) == "$parent" ]] || return 1
    while :; do
        mode=$(stat -c '%u:%a' -- "$parent") || return 1
        [[ $mode =~ ^0:([0-7]+)$ ]] && (( (8#${BASH_REMATCH[1]} & 022) == 0 )) || return 1
        [[ $parent != / ]] || break
        parent=${parent%/*}
        parent=${parent:-/}
    done
)

open_install_log() {
    local path=$INSTALL_LOG_PATH
    trusted_log_parent "${path%/*}" 2>/dev/null || return 0
    [[ ! -L $path ]] || return 0
    if [[ -e $path ]]; then
        [[ -f $path && $(stat -c '%u:%a:%h' -- "$path") == 0:600:1 ]] || return 0
    else
        (umask 077; set -o noclobber; : > "$path") 2>/dev/null || return 0
    fi
    if { printf '=== install %s ===\n' "$(install_timestamp)" >> "$path"; } 2>/dev/null; then
        INSTALL_LOG=$path
    fi
}

# Progress detail: recorded in the install log, shown only with --debug.
print_info() {
    log_line "[INFO] $1"
    if (( DEBUG )); then
        echo -e "${GREEN}[INFO]${NC} $1"
    fi
}

# Informational limitation or reassurance: same visibility as print_info.
print_note() {
    log_line "[NOTE] $1"
    if (( DEBUG )); then
        echo "[NOTE] $1"
    fi
}

print_warn() {
    log_line "[WARN] $1"
    echo -e "${YELLOW}[WARN]${NC} $1"
}

print_error() {
    log_line "[ERROR] $1"
    echo -e "${RED}[ERROR]${NC} $1"
}

check_root() {
    if [[ $EUID -ne 0 ]]; then
        print_error "This script must be run as root (use sudo)"
        exit 1
    fi
}

select_install_layout() {
    # Require both server and vendor unit to avoid redirecting unrelated installs.
    NATIVE_LAYOUT=0
    if [[ -f "${NATIVE_INSTALL_DIR}/${SERVICE_NAME}" &&
          -x "${NATIVE_INSTALL_DIR}/${SERVICE_NAME}" &&
          -f "${NATIVE_SYSTEMD_DIR}/${SERVICE_NAME}.service" ]]; then
        INSTALL_DIR="$NATIVE_INSTALL_DIR"
        CONFINE_DIR="$NATIVE_CONFINE_DIR"
        SYSTEMD_DIR="$NATIVE_SYSTEMD_DIR"
        NATIVE_LAYOUT=1
    else
        CONFINE_DIR="${CONFINE_DIR:-$INSTALL_DIR}"
    fi
}

# Return 0 for active, 1 for inactive, 2 for unknown. Never treat a failed
# inspection as permission to format/delete. Check both kernel and util-linux
# views, including aliases to the same inode. Other swap is never modified.
swap_is_active() {
    local listed kernel name rest active=1
    SWAP_HAS_OTHER=0
    # util-linux before 2.33 has no --output; /proc/swaps below is the kernel's own view.
    listed=$(swapon --show --noheadings --raw --output NAME 2>/dev/null) || listed=""
    if ! kernel=$(cat -- "$PROC_SWAPS_FILE") || [[ $kernel != Filename* ]]; then
        print_error "Cannot reliably inspect active swap; refusing unsafe changes." >&2
        return 2
    fi
    while read -r name rest; do
        [[ -z $name || $name == Filename ]] && continue
        if [[ $name == "$SWAP_FILE" || $name -ef "$SWAP_FILE" ]]; then
            active=0
        else
            SWAP_HAS_OTHER=1
        fi
    done <<< "${listed}
${kernel}"
    return "$active"
}

check_swap_fstab() {
    local line source rest contents count=0
    FSTAB_SWAP_ENTRY="${SWAP_FILE} none swap sw 0 0"
    if [[ ! -f $FSTAB_FILE || -L $FSTAB_FILE ]]; then
        print_error "Refusing non-regular/symlink fstab: ${FSTAB_FILE}; maintain it manually."
        return 1
    fi
    contents=$(cat -- "$FSTAB_FILE") || { print_error "Cannot read fstab; refusing to append."; return 1; }
    while IFS= read -r line || [[ -n $line ]]; do
        read -r source rest <<< "$line"
        if [[ $source == "$SWAP_FILE" ]]; then
            if [[ $line != "$FSTAB_SWAP_ENTRY" ]]; then
                print_error "Conflicting fstab entry for ${SWAP_FILE}; manual maintenance required."
                return 1
            fi
            count=$((count + 1))
        fi
    done <<< "$contents"
    if (( count > 1 )); then
        print_error "Duplicate fstab entries for ${SWAP_FILE}; manual maintenance required."
        return 1
    fi
    FSTAB_SWAP_COUNT=$count
}

persist_swap_fstab() (
    # Serialize cooperating installers, recheck, then append without replacing
    # the administrator's file. Never undo activation if persistence fails.
    exec 8< "$FSTAB_FILE" || return 1
    flock -x 8 || return 1
    check_swap_fstab || return 1
    if (( FSTAB_SWAP_COUNT == 0 )); then
        # A leading newline also handles an fstab lacking its final newline.
        printf '\n%s\n' "$FSTAB_SWAP_ENTRY" >> "$FSTAB_FILE" || return 1
    fi
)

check_owned_swap() {
    local identity metadata
    if [[ ! -f $SWAP_FILE || -L $SWAP_FILE || ! -f $SWAP_OWNER_FILE || -L $SWAP_OWNER_FILE ]] ||
       [[ $(stat -c '%u:%a:%h' -- "$SWAP_FILE") != 0:600:1 ]] ||
       [[ $(stat -c '%u:%a:%h' -- "$SWAP_OWNER_FILE") != 0:600:1 ]]; then
        print_error "Foreign or unsafe existing swapfile/ownership record; refusing to overwrite ${SWAP_FILE}."
        return 1
    fi
    identity=$(stat -c '%d:%i:%s' -- "$SWAP_FILE") || return 1
    metadata=$(cat -- "$SWAP_OWNER_FILE") || return 1
    if [[ $metadata != "${SWAP_OWNER_TAG}"$'\n'"${identity}" ]]; then
        print_error "Swapfile ownership record does not match; manual maintenance required."
        return 1
    fi
    # An owned swap is kept at whatever size it has; it is never resized.
    SWAP_SIZE_MB=$(( ${identity##*:} / 1048576 ))
}

# Target min(RAM rounded up to whole GiB, SWAP_MAX_MB); check_swap_disk may shrink it.
compute_swap_size() {
    local key value rest mem_kb=""
    while read -r key value rest; do
        if [[ $key == MemTotal: ]]; then
            mem_kb=$value
            break
        fi
    done < "$PROC_MEMINFO_FILE"
    if [[ ! $mem_kb =~ ^[0-9]{1,12}$ ]] || (( 10#$mem_kb == 0 )); then
        print_error "Cannot read MemTotal from ${PROC_MEMINFO_FILE}."
        return 1
    fi
    SWAP_SIZE_MB=$(( (10#$mem_kb + 1048575) / 1048576 * 1024 ))
    (( SWAP_SIZE_MB <= SWAP_MAX_MB )) || SWAP_SIZE_MB=$SWAP_MAX_MB
}

check_swap_disk() {
    local fs space total available reserve room
    fs=$(stat -f -c '%T' -- "$SWAP_DIR") || return 1
    case "$fs" in
        ext2/ext3|ext2|ext3|ext4|xfs) ;;
        *)
            print_error "Automatic swap creation is unsupported on ${fs} (including CoW/btrfs/network filesystems); provision swap manually."
            return 1
            ;;
    esac
    space=$(LC_ALL=C df -Pk -- "$SWAP_DIR" | awk 'NR == 2 {print $2, $4}') || return 1
    read -r total available <<< "$space"
    if [[ ! $total =~ ^[0-9]+$ || ! $available =~ ^[0-9]+$ ]]; then
        print_error "Cannot determine filesystem free space; refusing swap creation."
        return 1
    fi
    # Keep at least 1 GiB AND 10% of the filesystem free after allocation.
    reserve=$((total / 10))
    (( reserve >= 1048576 )) || reserve=1048576
    room=$(( (available - reserve) / 1024 ))
    if (( room < SWAP_SIZE_MB )); then
        SWAP_SIZE_MB=$room
    fi
    if (( SWAP_SIZE_MB < SWAP_MIN_MB )); then
        print_error "Insufficient disk space: swap needs ${SWAP_MIN_MB} MiB while leaving max(1 GiB, 10% of filesystem) free."
        return 1
    fi
}

cleanup_new_swap() {
    local result=$1 state
    if (( swap_created && ! swap_activated )); then
        if swap_is_active; then state=0; else state=$?; fi
        if (( state == 1 )) && [[ -n $swap_identity ]] &&
           [[ $(stat -c '%d:%i' -- "$SWAP_FILE") == "$swap_identity" ]]; then
            if rm -f -- "$SWAP_FILE"; then
                if (( owner_created )); then rm -f -- "$SWAP_OWNER_FILE"; fi
            fi
        else
            print_warn "Keeping ${SWAP_FILE}: active, activation uncertain, or identity changed. Manual inspection required."
        fi
    fi
    return "$result"
}

configure_swap() (
    # Isolate umask, descriptors and traps from the normal installer. Holding a
    # directory lock avoids creating a lock file or touching an existing swap.
    set -o pipefail
    umask 077
    # EXIT after a signal may run after Bash unwinds function locals. Keep trap
    # state in this subshell, not in local variables (nothing leaks to main).
    swap_created=0 owner_created=0 swap_activated=0 swap_identity=""
    local state metadata
    trap 'cleanup_new_swap "$?"' EXIT
    trap 'exit 129' HUP
    trap 'exit 130' INT
    trap 'exit 143' TERM

    if swap_is_active; then state=0; else state=$?; fi
    (( state != 2 )) || return 1
    if (( SWAP_HAS_OTHER )); then
        print_info "Host already has swap; leaving it as is and skipping Agent Computer swap."
        return 0
    fi
    if [[ ! -e $SWAP_DIR && ! -L $SWAP_DIR ]]; then
        mkdir -m 0700 -- "$SWAP_DIR" || return 1
    fi
    if [[ ! -d $SWAP_DIR || -L $SWAP_DIR ]]; then
        print_error "${SWAP_DIR} must be a root-owned, non-symlink directory; refusing to alter an existing path."
        return 1
    fi
    case $(stat -c '%u:%g:%a' -- "$SWAP_DIR") in
        "0:0:700"|"0:${SERVICE_GID}:710") ;;
        *)
            print_error "${SWAP_DIR} must be root:root 0700 or root:${SERVICE_GROUP} 0710; refusing to alter an existing directory."
            return 1
            ;;
    esac
    exec 9< "$SWAP_DIR" || return 1
    flock -n 9 || { print_error "Another Agent Computer swap operation is running."; return 1; }
    if swap_is_active; then state=0; else state=$?; fi
    (( state != 2 )) || return 1
    if (( SWAP_HAS_OTHER )); then
        print_info "Host swap appeared concurrently; skipping Agent Computer swap."
        return 0
    fi
    check_swap_fstab || return 1

    if [[ -e $SWAP_FILE || -L $SWAP_FILE || -e $SWAP_OWNER_FILE || -L $SWAP_OWNER_FILE ]] || (( state == 0 )); then
        check_owned_swap || return 1
        if (( state == 0 )); then
            print_info "Agent Computer swap is already active at ${SWAP_SIZE_MB} MiB; skipping activation and formatting."
            persist_swap_fstab || { print_error "Active swap retained; fstab persistence failed. Repair manually."; return 1; }
            return 0
        fi
        print_info "Activating the existing owned swapfile without reformatting."
    else
        compute_swap_size || return 1
        check_swap_disk || return 1
        # Exclusive creation: never truncate a pre-existing file, even on a race.
        (set -o noclobber; : > "$SWAP_FILE") || return 1
        swap_created=1
        swap_identity=$(stat -c '%d:%i' -- "$SWAP_FILE") || return 1
        chown 0:0 -- "$SWAP_FILE" || return 1
        chmod 0600 -- "$SWAP_FILE" || return 1
        # ext4/xfs accept preallocated swap extents; swapon remains the final
        # kernel/FS compatibility check, so do not hide its errors.
        if ! fallocate -l "$((SWAP_SIZE_MB * 1048576))" -- "$SWAP_FILE" ||
           [[ $(stat -c '%s' -- "$SWAP_FILE") != "$((SWAP_SIZE_MB * 1048576))" ]]; then
            print_error "Swap allocation failed; cleaning only this run's inactive new file."
            return 1
        fi
        mkswap "$SWAP_FILE" || { print_error "mkswap failed; no existing swap was modified."; return 1; }
        metadata=$(stat -c '%d:%i:%s' -- "$SWAP_FILE") || return 1
        (set -o noclobber; : > "$SWAP_OWNER_FILE") || return 1
        owner_created=1
        printf '%s\n%s\n' "$SWAP_OWNER_TAG" "$metadata" > "$SWAP_OWNER_FILE" || return 1
        chmod 0600 -- "$SWAP_OWNER_FILE" || return 1
    fi
    if ! swapon "$SWAP_FILE"; then
        print_error "swapon failed (see kernel/filesystem error above); existing/possibly active swap is preserved."
        return 1
    fi
    swap_activated=1
    persist_swap_fstab || { print_error "Swap is active but fstab persistence failed; kept active. Repair manually."; return 1; }
    print_info "Agent Computer swap: ${SWAP_SIZE_MB} MiB at ${SWAP_FILE}."
)

check_swappiness_file() {
    local content value
    if [[ -e $SWAPPINESS_FILE || -L $SWAPPINESS_FILE ]]; then
        if [[ ! -f $SWAPPINESS_FILE || -L $SWAPPINESS_FILE ]] ||
           [[ $(stat -c '%u:%a:%h' -- "$SWAPPINESS_FILE") != 0:644:1 ]]; then
            print_error "Refusing foreign/unsafe sysctl file: ${SWAPPINESS_FILE}."
            return 1
        fi
        content=$(cat -- "$SWAPPINESS_FILE") || return 1
        value=${content#"${SWAPPINESS_OWNER_TAG}"$'\n'"vm.swappiness="}
        if [[ ! $value =~ ^[0-9]{1,3}$ ]] || (( 10#$value > 200 )) ||
           [[ $content != "${SWAPPINESS_OWNER_TAG}"$'\n'"vm.swappiness=${value}" ]]; then
            print_error "Sysctl file is not exclusively installer-owned content; refusing to overwrite ${SWAPPINESS_FILE}."
            return 1
        fi
    fi
}

remove_swappiness_settings() (
    local file=$1 line metadata uid gid mode changed=0
    tmp=""
    trap 'if [[ -n $tmp ]]; then rm -f -- "$tmp"; fi' EXIT
    trap 'exit 129' HUP
    trap 'exit 130' INT
    trap 'exit 143' TERM

    [[ -f $file && ! -L $file ]] || { print_error "Refusing unsafe sysctl config: ${file}."; return 1; }
    while IFS= read -r line || [[ -n $line ]]; do
        if [[ $line =~ ^[[:space:]]*-?[[:space:]]*vm[./]swappiness[[:space:]]*= ]]; then
            changed=1
            break
        fi
    done < "$file" || { print_error "Cannot read sysctl config: ${file}."; return 1; }
    (( changed )) || return 0

    tmp=$(mktemp "${file}.XXXXXX") || return 1
    while IFS= read -r line; do
        [[ $line =~ ^[[:space:]]*-?[[:space:]]*vm[./]swappiness[[:space:]]*= ]] && continue
        printf '%s\n' "$line" >> "$tmp" || return 1
    done < "$file" || { print_error "Cannot read sysctl config: ${file}."; return 1; }
    if [[ -n $line && ! $line =~ ^[[:space:]]*-?[[:space:]]*vm[./]swappiness[[:space:]]*= ]]; then
        printf '%s' "$line" >> "$tmp" || return 1
    fi

    metadata=$(stat -c '%u:%g:%a' -- "$file") || return 1
    IFS=: read -r uid gid mode <<< "$metadata"
    chown "${uid}:${gid}" -- "$tmp" || return 1
    chmod "$mode" -- "$tmp" || return 1
    mv -f -- "$tmp" "$file" || return 1
    tmp=""
    print_info "Removed conflicting vm.swappiness setting from ${file}."
)

remove_conflicting_swappiness() {
    local entry target
    for entry in "$SYSCTL_DIR"/*.conf "$SYSCTL_CONF_FILE"; do
        [[ $entry == "$SWAPPINESS_FILE" ]] && continue
        [[ -e $entry || -L $entry ]] || continue
        target=$entry
        if [[ -L $entry ]]; then
            target=$(readlink -f -- "$entry") || {
                print_error "Cannot resolve sysctl config symlink: ${entry}."
                return 1
            }
        fi
        [[ -f $target ]] || continue
        remove_swappiness_settings "$target" || return 1
    done
}

configure_swappiness() (
    # Subshell state must survive function-local unwinding on signal/EXIT.
    tmp=""
    trap 'if [[ -n $tmp ]]; then rm -f -- "$tmp"; fi' EXIT
    trap 'exit 129' HUP
    trap 'exit 130' INT
    trap 'exit 143' TERM
    exec 9< "$SYSCTL_DIR" || return 1
    flock -n 9 || { print_error "Another sysctl configuration operation is running."; return 1; }
    check_swappiness_file || return 1
    remove_conflicting_swappiness || return 1
    print_warn "vm.swappiness=${SWAPPINESS} affects the ENTIRE HOST, not only Agent Computer."
    tmp=$(mktemp "${SWAPPINESS_FILE}.XXXXXX") || return 1
    printf '%s\nvm.swappiness=%s\n' "$SWAPPINESS_OWNER_TAG" "$SWAPPINESS" > "$tmp" || return 1
    chown 0:0 -- "$tmp" || return 1
    chmod 0644 -- "$tmp" || return 1
    mv -f -- "$tmp" "$SWAPPINESS_FILE" || { print_error "Failed to persist ${SWAPPINESS_FILE}."; return 1; }
    tmp=""
    sysctl -p "$SWAPPINESS_FILE" || { print_error "Failed to load ${SWAPPINESS_FILE}."; return 1; }
    local actual
    actual=$(sysctl -n vm.swappiness) || { print_error "Failed to read runtime vm.swappiness."; return 1; }
    if [[ $actual != "$SWAPPINESS" ]]; then
        print_error "Runtime vm.swappiness=${actual}, expected ${SWAPPINESS}."
        return 1
    fi
)

configure_host_memory() {
    local command_name rc=0 have_swap_tools=1
    for command_name in stat flock sysctl readlink; do
        command -v "$command_name" >/dev/null || { print_error "Host memory configuration requires ${command_name}."; return 1; }
    done
    check_swappiness_file || return 1
    for command_name in swapon mkswap fallocate df; do
        if ! command -v "$command_name" >/dev/null; then
            print_warn "Swap configuration requires ${command_name}; skipping Agent Computer swap."
            have_swap_tools=0
            break
        fi
    done
    # Swap is best effort so that it can never block an (unattended) upgrade,
    # but an interrupting signal still aborts the whole install.
    if (( have_swap_tools )); then
        configure_swap || rc=$?
        if (( rc > 128 )); then
            return 1
        fi
        if (( rc )); then
            print_warn "Agent Computer swap was not configured; continuing installation without it."
        fi
    fi
    configure_swappiness || return 1
}

print_memory_guidance() {
    echo "Idle memory reclaim: a paused Computer keeps its memory until it is"
    echo "reclaimed. File cache can be released without swap; anonymous memory"
    echo "is limited by host swap and cgroup swap limits, so an idle Computer may"
    echo "keep more memory than expected."
}

check_confine_payload() {
    if [[ -e ./confine || -L ./confine || -e ./confine-helper || -L ./confine-helper ]]; then
        if [[ ! -f ./confine || -L ./confine || ! -f ./confine-helper || -L ./confine-helper ]]; then
            print_error "Payload must include regular confine and confine-helper files together."
            return 1
        fi
    fi
}

check_dependencies() {
    print_info "Checking dependencies..."
    check_confine_payload || exit 1
    if ! command -v systemctl &> /dev/null; then
        print_error "systemd is not available on this system."
        exit 1
    fi

    test -f ./${SERVICE_NAME} && print_info "Binary found: ./${SERVICE_NAME}" || { print_error "Binary not found: ./${SERVICE_NAME}"; exit 1; }

    if [[ ! -f ./confine ]]; then
        print_warn "confine binary not bundled. local-restricted mode requires working confine and bwrap helpers; startup will fail rather than fall back to local."
    fi

    print_info "Dependencies check passed."
}

stdin_is_terminal() {
    [[ -t 0 ]]
}

# "No" is the answer whenever nobody can answer, so an unattended run never
# waits for input.
confirm() {
    local answer
    (( ASSUME_YES )) && return 0
    stdin_is_terminal || return 1
    # read -p hides its prompt unless bash sees a terminal itself.
    printf '%s [Y/n] ' "$1"
    read -r answer || return 1
    [[ -z $answer || $answer == [Yy]* ]]
}

# Prints nothing itself. The first option is what --yes accepts and what an
# empty answer selects; the second one, also the choice without a terminal or
# at end of input, must never change the host.
choose_option() {
    CHOICE=2
    (( ASSUME_YES )) && { CHOICE=1; return 0; }
    stdin_is_terminal || return 0
    local answer
    printf '  [1] %s\n  [2] %s\n' "$2" "$3"
    while :; do
        printf 'Choose [1/2], Enter for 1: '
        if ! read -r answer; then return 0; fi
        case $answer in
            ""|1) CHOICE=1; return 0 ;;
            2) return 0 ;;
            *) print_warn "Enter 1 or 2." ;;
        esac
    done
}

docker_ready() {
    command -v docker >/dev/null 2>&1 && docker info >/dev/null 2>&1
}

# confine passes --disable-userns, which bwrap only learned in 0.6.0.
bubblewrap_ready() {
    local version
    command -v bwrap >/dev/null 2>&1 || return 1
    version=$(bwrap --version 2>/dev/null | awk '{print $NF}') || return 1
    [[ $version =~ ^([0-9]+)\.([0-9]+) ]] && (( BASH_REMATCH[1] > 0 || BASH_REMATCH[2] >= 6 ))
}

load_docker_image() {
    DOCKER_IMAGE=""
    if [[ -f ./docker-image ]]; then
        DOCKER_IMAGE=$(tr -d '[:space:]' < ./docker-image)
    fi
}

detect_platform() {
    local identifier
    PLATFORM_ID="" PLATFORM_VERSION="" PLATFORM_CODENAME="" PACKAGE_MANAGER=""
    PLATFORM_ID=$(. "$OS_RELEASE_FILE" 2>/dev/null; printf '%s' "${ID:-}") || return 1
    PLATFORM_VERSION=$(. "$OS_RELEASE_FILE" 2>/dev/null; printf '%s' "${VERSION_ID:-}") || return 1
    PLATFORM_CODENAME=$(. "$OS_RELEASE_FILE" 2>/dev/null; printf '%s' "${VERSION_CODENAME:-${UBUNTU_CODENAME:-}}") || return 1
    identifier=${PLATFORM_ID%% *}
    PLATFORM_ID=$(printf '%s' "$identifier" | tr '[:upper:]' '[:lower:]')
    if command -v apt-get >/dev/null 2>&1; then
        PACKAGE_MANAGER=apt-get
    elif command -v dnf >/dev/null 2>&1; then
        PACKAGE_MANAGER=dnf
    elif command -v yum >/dev/null 2>&1; then
        PACKAGE_MANAGER=yum
    elif command -v zypper >/dev/null 2>&1; then
        PACKAGE_MANAGER=zypper
    fi
    [[ -n $PLATFORM_ID && -n $PACKAGE_MANAGER ]]
}

# Classify the host for Docker installation: an APT codename, a DNF repository
# release, or the distribution's own package. Anything else is left to the
# administrator rather than guessed.
docker_source() {
    local major
    DOCKER_KIND="" DOCKER_ARG1="" DOCKER_ARG2=""
    major=${PLATFORM_VERSION%%.*}
    case $PLATFORM_ID in
        ubuntu|debian)
            [[ -n $PLATFORM_CODENAME ]] || return 1
            DOCKER_KIND=apt DOCKER_ARG1=$PLATFORM_ID DOCKER_ARG2=$PLATFORM_CODENAME ;;
        centos)
            if (( major == 7 )); then
                DOCKER_KIND=repo DOCKER_ARG1=centos DOCKER_ARG2=7
            else
                DOCKER_KIND=repo DOCKER_ARG1=centos DOCKER_ARG2=$major
            fi
            [[ $DOCKER_ARG2 =~ ^(7|8|9|10)$ ]] || return 1 ;;
        anolis)
            # Docker has no Anolis repository; its el8 packages fit Anolis 8.
            (( major == 8 )) || return 1
            DOCKER_KIND=repo DOCKER_ARG1=centos DOCKER_ARG2=8 ;;
        rhel|rocky|almalinux)
            [[ $major =~ ^(8|9|10)$ ]] || return 1
            DOCKER_KIND=repo DOCKER_ARG1=rhel DOCKER_ARG2=$major ;;
        alinux)
            case $major in
                3) DOCKER_KIND=repo DOCKER_ARG1=rhel DOCKER_ARG2=8 ;;
                4) if [[ $PACKAGE_MANAGER == apt-get ]]; then
                       DOCKER_KIND=apt DOCKER_ARG1=debian DOCKER_ARG2=bookworm
                   else
                       DOCKER_KIND=distro
                   fi ;;
                *) return 1 ;;
            esac ;;
        fedora)
            (( major >= 24 )) || return 1
            DOCKER_KIND=repo DOCKER_ARG1=fedora DOCKER_ARG2=$major ;;
        opensuse*|sles)
            DOCKER_KIND=distro ;;
        *) return 1 ;;
    esac
    case $DOCKER_KIND in
        apt) [[ $PACKAGE_MANAGER == apt-get ]] || return 1 ;;
        repo) [[ $PACKAGE_MANAGER == dnf || $PACKAGE_MANAGER == yum ]] || return 1 ;;
    esac
    return 0
}

install_docker_apt() {
    local key="$APT_DOCKER_KEY" list="$APT_DOCKER_LIST"
    apt-get update || return 1
    apt-get install -y ca-certificates curl gnupg || return 1
    if [[ ! -f $key ]]; then
        install -m 0755 -d "${key%/*}" || return 1
        curl -fsSL "${DOCKER_MIRROR}/$1/gpg" | gpg --dearmor -o "$key" || return 1
        chmod a+r "$key" || return 1
    fi
    # Never replace sources or keys an administrator already manages.
    [[ -f $list ]] || printf 'deb [arch=%s signed-by=%s] %s/%s %s stable\n' \
        "$(dpkg --print-architecture)" "$key" "$DOCKER_MIRROR" "$1" "$2" > "$list"
    apt-get update || return 1
    # Recommends pull in tools the rootful service never uses, such as git.
    apt-get install -y --no-install-recommends docker-ce docker-ce-cli containerd.io docker-buildx-plugin docker-compose-plugin
}

install_docker_repo() {
    local repo="$DNF_DOCKER_REPO"
    if [[ ! -f $repo ]]; then
        cat > "$repo" << EOF || return 1
[docker-ce-stable]
name=Docker CE Stable - \$basearch
baseurl=${DOCKER_MIRROR}/$1/$2/\$basearch/stable
enabled=1
gpgcheck=1
gpgkey=${DOCKER_MIRROR}/$1/gpg
EOF
    fi
    "$PACKAGE_MANAGER" install -y docker-ce docker-ce-cli containerd.io docker-buildx-plugin docker-compose-plugin
}

install_docker_distro() {
    if [[ $PACKAGE_MANAGER == zypper ]]; then
        zypper --non-interactive install docker
    else
        # Alibaba Cloud Linux 4 ships Docker in its optional "plus" repository.
        dnf config-manager --set-enabled alinux4-plus >/dev/null 2>&1 ||
            yum-config-manager --enable alinux4-plus >/dev/null 2>&1 || true
        "$PACKAGE_MANAGER" install -y docker
    fi
}

install_docker() {
    case $DOCKER_KIND in
        apt) install_docker_apt "$DOCKER_ARG1" "$DOCKER_ARG2" ;;
        repo) install_docker_repo "$DOCKER_ARG1" "$DOCKER_ARG2" ;;
        distro) install_docker_distro ;;
    esac
}

# $1 is the reason; it is shown again in the mode summary.
print_docker_unavailable() {
    DOCKER_BLOCKER=$1
    print_warn "Docker mode is unavailable: ${1}. Commands will run on this host only."
    echo "  Install Docker yourself: https://docs.docker.com/engine/install/"
    echo "  Add '${SERVICE_USER}' to the docker group if it exists, then re-run this installer."
    if [[ -n $DOCKER_IMAGE ]]; then
        echo "  Or download the docker image yourself once Docker is available: docker pull ${DOCKER_IMAGE}"
    fi
}

print_docker_options() {
    echo ""
    echo "Agent Computer needs a place to run the commands and code the agent writes."
    echo ""
    echo "  1) docker mode (recommended)"
    echo "     Commands run inside a container desktop, isolated from this system."
    echo "     Needs Docker and a large image download. Releasing the memory of an idle"
    echo "     container needs swap, so the installer also adds a swap file if the host"
    echo "     has none (up to $((SWAP_MAX_MB / 1024)) GiB) and sets vm.swappiness=${SWAPPINESS},"
    echo "     which affects the whole host."
    echo ""
    echo "  2) On this host only"
    echo "     Commands run directly on this system as user ${SERVICE_USER}, which has"
    echo "     passwordless sudo. Nothing is installed and swap is left alone."
    echo ""
    echo "The execution mode can be changed later in Admin Console > Settings."
    echo ""
}

# Decides whether docker mode is set up. Docker that is already reachable is
# enough; otherwise the user chooses between setting Docker up and running
# everything on this host.
choose_docker() {
    local first
    if (( SKIP_DOCKER )); then
        print_info "Docker setup skipped (--no-docker); commands will run on this host only."
        DOCKER_BLOCKER="disabled with --no-docker"
        return 0
    fi
    if docker_ready; then
        DOCKER_CHOSEN=1
        print_info "Docker is available: docker mode will be set up."
        return 0
    fi
    if ! stdin_is_terminal && (( ! ASSUME_YES )); then
        DOCKER_BLOCKER="not set up; re-run this installer to enable it"
        print_warn "There is no terminal to ask, so nothing is installed and commands will run on this host only."
        print_warn "Re-run this installer on a terminal, or with -- --yes, to enable docker mode."
        echo "  To install Docker yourself: https://docs.docker.com/engine/install/"
        return 0
    fi
    DOCKER_VERSION=$(docker --version 2>/dev/null || true)
    if [[ -n $DOCKER_VERSION ]]; then
        first="Start Docker and enable docker mode (downloads the docker image)"
    else
        first="Install Docker and enable docker mode (downloads the docker image)"
    fi
    print_docker_options
    choose_option "" "$first" "Run on this host only; re-run this installer to enable docker mode"
    if (( CHOICE == 1 )); then
        DOCKER_CHOSEN=1
        DOCKER_CONSENTED=1
        return 0
    fi
    DOCKER_BLOCKER="not set up; re-run this installer to enable it"
    print_info "Commands will run on this host only."
}

# Runs after the user chose docker mode. An existing Docker installation is
# never modified; starting its stopped service is the only change offered.
ensure_docker() {
    local version=$DOCKER_VERSION
    if docker_ready; then
        DOCKER_READY=1
        print_info "Docker is available for docker mode."
        return 0
    fi
    if [[ -n $version ]]; then
        systemctl enable --now docker || true
        if docker_ready; then
            DOCKER_READY=1
            print_info "Docker started: ${version}"
            return 0
        fi
        print_docker_unavailable "Docker is installed (${version}) but its daemon is not reachable"
        return 0
    fi
    if ! detect_platform || ! docker_source; then
        print_warn "Automatic Docker installation does not support this system; nothing was changed."
        print_docker_unavailable "automatic Docker installation does not support this system"
        return 0
    fi
    print_info "Installing Docker..."
    if install_docker && systemctl enable --now docker && docker_ready; then
        DOCKER_READY=1
        print_info "Docker installed: $(docker --version)"
    else
        print_warn "Docker installation failed; see the package manager output above."
        print_docker_unavailable "Docker installation failed"
    fi
}

pull_docker_image() {
    if docker image inspect "$DOCKER_IMAGE" >/dev/null 2>&1; then
        DOCKER_IMAGE_PRESENT=1
        print_info "Docker image is already downloaded: ${DOCKER_IMAGE} (skipping installer predownload)."
        return 0
    fi
    print_info "Docker image: ${DOCKER_IMAGE}"
    if (( ! DOCKER_CONSENTED )) &&
       ! confirm "Download it now? It can be several GB, depending on your network."; then
        print_note "Docker image not downloaded by the installer. The service pulls the latest official image when it first creates a Computer."
        return 0
    fi
    if docker pull "$DOCKER_IMAGE"; then
        DOCKER_IMAGE_PRESENT=1
        print_info "Docker image downloaded."
    else
        print_warn "Docker image download failed. The service will try to pull the latest official image when it first creates a Computer."
    fi
}

# True when the numeric major.minor of $1 is lower than that of $2.
version_older() {
    local -a left right
    local i
    IFS=. read -r -a left <<< "${1%%-*}"
    IFS=. read -r -a right <<< "${2%%-*}"
    for i in 0 1; do
        if (( ${left[$i]:-0} != ${right[$i]:-0} )); then
            return $(( ${left[$i]:-0} >= ${right[$i]:-0} ))
        fi
    done
    return 1
}

# A reachable daemon is not all docker mode needs. The server and its image
# are amd64, and the bundled Docker client speaks API 1.40 and later.
check_docker_requirements() {
    local api
    api=$(docker version --format '{{.Server.APIVersion}}' 2>/dev/null || true)
    if [[ $(uname -m) != x86_64 ]]; then
        DOCKER_BLOCKER="the docker image needs an x86_64 host, not $(uname -m)"
    elif [[ -z $api ]] || version_older "$api" 1.40; then
        DOCKER_BLOCKER="Docker Engine 19.03 or newer is required; its API version is ${api:-unknown}"
    else
        check_docker_kernel
        return 0
    fi
    DOCKER_READY=0
    print_warn "Docker mode is unavailable on this host: ${DOCKER_BLOCKER}."
}

# Linux 5.19 introduced cgroup v2 memory.reclaim; cgroup v1 cannot reclaim.
check_docker_kernel() {
    local kernel cgroup
    kernel=$(uname -r)
    cgroup=$(stat -fc %T "$CGROUP_ROOT" 2>/dev/null || true)
    if version_older "${kernel%%-*}" 5.19; then
        RECLAIM_EXPECTED=0
        print_note "Linux ${kernel} is older than 5.19. An idle Computer keeps its memory until it is destroyed."
    elif [[ $cgroup != cgroup2fs ]]; then
        RECLAIM_EXPECTED=0
        print_note "cgroup v2 is not mounted at ${CGROUP_ROOT}. An idle Computer keeps its memory until it is destroyed."
    elif ! grep -qw memory "${CGROUP_ROOT}/cgroup.controllers" 2>/dev/null; then
        RECLAIM_EXPECTED=0
        print_note "The memory cgroup controller is unavailable. An idle Computer keeps its memory until it is destroyed."
    fi
    if [[ $cgroup != cgroup2fs && ! -d ${CGROUP_ROOT}/freezer ]]; then
        print_note "The cgroup freezer is unavailable. An idle Computer keeps running and using CPU."
    fi
    if ! command -v sudo >/dev/null 2>&1; then
        print_note "sudo is not installed. Without it the service account cannot reclaim an idle Computer's memory."
    fi
}

# Pausing and memory.reclaim depend on the kernel and on write access to the
# container's cgroup, so a throwaway container from the real image tries both.
verify_docker_idle() {
    local id pid group reclaim_status reclaim_error
    if ! id=$(docker run -d --rm --entrypoint sleep --name "agentcomputer-install-check-$$" \
                   "$DOCKER_IMAGE" infinity 2>/dev/null); then
        print_note "Could not test container pause and memory reclaim with the docker image."
        return 0
    fi
    if docker pause "$id" >/dev/null 2>&1 &&
       [[ $(docker inspect -f '{{.State.Status}}' "$id" 2>/dev/null || true) == paused ]]; then
        print_info "Container pause: supported."
    else
        print_note "Containers cannot be paused here. An idle Computer keeps running and using CPU."
    fi
    docker unpause "$id" >/dev/null 2>&1 || true
    if (( RECLAIM_EXPECTED )); then
        pid=$(docker inspect -f '{{.State.Pid}}' "$id" 2>/dev/null || true)
        group=$(awk -F: '$1 == 0 { print $3 }' "${PROC_ROOT}/${pid:-0}/cgroup" 2>/dev/null || true)
        if [[ -n $group ]]; then
            reclaim_status=0
            reclaim_error=$(LC_ALL=C echo 1M 2>&1 > "${CGROUP_ROOT}${group}/memory.reclaim") || reclaim_status=$?
            # The kernel answers EAGAIN when there is nothing left to reclaim, which is
            # also what an idle Computer with a clean cache looks like.
            if (( reclaim_status == 0 )) || [[ $reclaim_error == *"Resource temporarily unavailable"* ]]; then
                print_info "Idle memory reclaim: supported."
            else
                print_note "Memory reclaim is unavailable here. An idle Computer keeps its memory until it is destroyed."
            fi
        else
            print_note "Memory reclaim is unavailable here. An idle Computer keeps its memory until it is destroyed."
        fi
    fi
    docker rm -f "$id" >/dev/null 2>&1 || true
}

install_bubblewrap() {
    if [[ $PACKAGE_MANAGER == apt-get ]]; then
        apt-get update || return 1
        apt-get install -y bubblewrap
    elif [[ $PACKAGE_MANAGER == zypper ]]; then
        zypper --non-interactive install bubblewrap
    else
        "$PACKAGE_MANAGER" install -y bubblewrap
    fi
}

ensure_bubblewrap() {
    if bubblewrap_ready || [[ ! -f ./confine ]]; then
        return 0
    fi
    # Ask only when the installation can actually be performed.
    detect_platform || return 0
    case $PACKAGE_MANAGER in
        apt-get|dnf|yum|zypper) ;;
        *) return 0 ;;
    esac
    echo ""
    echo "Commands that run on this host can be restricted:"
    echo "  1) local-restricted: confine runs them in an isolation environment with limited access"
    echo "     to files and the network. Needs bubblewrap 0.6.0 or newer, which the"
    echo "     installer adds with the package manager."
    echo "  2) local: no restrictions."
    echo "Both stay selectable in Admin Console > Settings; this only decides"
    echo "whether local-restricted will be available."
    echo ""
    choose_option "" "Install bubblewrap and enable local-restricted mode" "Skip; commands on this host run without restrictions"
    if (( CHOICE == 2 )); then
        return 0
    fi
    print_info "Installing bubblewrap..."
    if ! install_bubblewrap; then
        print_warn "bubblewrap installation failed; see the package manager output above."
    elif ! bubblewrap_ready; then
        # RHEL 8 and its derivatives still ship 0.4.0.
        print_warn "This system's package manager provides only $(bwrap --version 2>/dev/null || echo an old bubblewrap);"
        print_warn "  local-restricted needs 0.6.0 or newer. Install a newer bubblewrap yourself, then re-run this installer."
    fi
}

# Runs only after the user chose docker mode. Host memory is changed once
# docker mode is known to work, so a failed Docker setup leaves it alone.
# Docker failures never abort the installation.
setup_docker() {
    load_docker_image
    ensure_docker
    if (( ! DOCKER_READY )); then
        return 0
    fi
    check_docker_requirements
    if (( ! DOCKER_READY )); then
        return 0
    fi
    configure_host_memory || return $?
    if [[ -n $DOCKER_IMAGE ]]; then
        pull_docker_image
        if (( DOCKER_IMAGE_PRESENT )); then
            verify_docker_idle
        fi
    fi
    return 0
}

# Runs before create_user so that a freshly installed Docker provides the group
# the service user must join.
prepare_execution_modes() {
    choose_docker
    if (( DOCKER_CHOSEN )); then
        setup_docker || return $?
    elif [[ -e $SWAP_FILE || -e $SWAPPINESS_FILE ]]; then
        print_info "The Agent Computer swap file and vm.swappiness setting from an earlier installation are left in place."
    fi
    ensure_bubblewrap
    return 0
}

# Runs before any host change so a new install never stops half-way on an ID clash.
check_service_account() {
    local entry gid
    if id "${SERVICE_USER}" &>/dev/null; then
        return 0
    fi
    if entry=$(getent passwd "${SERVICE_UID}"); then
        print_error "UID ${SERVICE_UID} is already used by '${entry%%:*}'; '${SERVICE_USER}' requires UID ${SERVICE_UID}."
        exit 1
    fi
    if entry=$(getent group "${SERVICE_GROUP}"); then
        IFS=: read -r _ _ gid _ <<< "${entry}"
        if [[ ${gid} != "${SERVICE_GID}" ]]; then
            print_error "Group '${SERVICE_GROUP}' has GID ${gid}; GID ${SERVICE_GID} is required. Fix with: groupmod -g ${SERVICE_GID} ${SERVICE_GROUP}"
            exit 1
        fi
    elif entry=$(getent group "${SERVICE_GID}"); then
        print_error "GID ${SERVICE_GID} is already used by group '${entry%%:*}'; '${SERVICE_GROUP}' requires GID ${SERVICE_GID}."
        exit 1
    fi
}

# Upgrades must not fail here: the installer often runs unattended.
warn_service_id_mismatch() {
    local uid gid
    uid=$(id -u "${SERVICE_USER}")
    gid=$(id -g "${SERVICE_USER}")
    if [[ "${uid}:${gid}" == "${SERVICE_UID}:${SERVICE_GID}" ]]; then
        return 0
    fi
    print_warn "User '${SERVICE_USER}' has UID:GID ${uid}:${gid}, but docker images expect ${SERVICE_UID}:${SERVICE_GID}."
    print_warn "Docker containers cannot write ${WORKSPACE} until migrated. Continuing; to migrate, as root:"
    echo "  systemctl stop ${SERVICE_NAME}"
    echo "  groupmod -g ${SERVICE_GID} ${SERVICE_GROUP}"
    echo "  usermod -u ${SERVICE_UID} -g ${SERVICE_GID} ${SERVICE_USER}"
    echo "  chown -R ${SERVICE_USER}:${SERVICE_GROUP} ${HOME_DIR} ${CONFIG_DIR} ${LOG_DIR} ${DATA_DIR}"
    echo "  docker rm -f \$(docker ps -aq --filter label=agentcomputer.owner)  # software installed in Docker containers is lost"
    echo "  systemctl start ${SERVICE_NAME}"
}

create_user() {
    if id "${SERVICE_USER}" &>/dev/null; then
        print_info "User '${SERVICE_USER}' already exists"
        warn_service_id_mismatch
    else
        if ! getent group "${SERVICE_GROUP}" &>/dev/null; then
            groupadd --system -g "${SERVICE_GID}" "${SERVICE_GROUP}"
        fi
        print_info "Creating system user '${SERVICE_USER}'..."
        useradd --system -u "${SERVICE_UID}" -g "${SERVICE_GROUP}" --create-home --home-dir "${HOME_DIR}" --shell /usr/sbin/nologin "${SERVICE_USER}"
        print_info "User '${SERVICE_USER}' created with UID:GID ${SERVICE_UID}:${SERVICE_GID} and home ${HOME_DIR}"
    fi

    if (( ! SKIP_DOCKER )) && getent group docker &>/dev/null; then
        if id -nG "${SERVICE_USER}" | grep -qw docker; then
            print_info "User '${SERVICE_USER}' already in docker group"
        else
            usermod -aG docker "${SERVICE_USER}"
            print_info "User '${SERVICE_USER}' added to docker group"
        fi
    fi
}

configure_sudoers() {
    print_info "Configuring passwordless sudo for '${SERVICE_USER}'..."

    if ! command -v sudo &> /dev/null; then
        print_warn "sudo is not installed; skipping sudoers setup."
        print_warn "  Install sudo and re-run the installer to grant host ops privileges."
        return
    fi

    if [[ ! -d "${SUDOERS_DIR}" ]]; then
        print_warn "${SUDOERS_DIR} does not exist; skipping sudoers setup."
        return
    fi

    local visudo_bin
    visudo_bin=$(command -v visudo 2>/dev/null || true)
    if [[ -z ${visudo_bin} ]]; then
        print_warn "visudo not found; skipping sudoers setup rather than installing an unvalidated rule."
        return
    fi

    if ! grep -qE '^[[:space:]]*[@#]includedir[[:space:]]+/etc/sudoers.d' /etc/sudoers; then
        print_warn "/etc/sudoers has no '#includedir /etc/sudoers.d' or '@includedir /etc/sudoers.d' line."
        print_warn "  The rule will be written but sudo will ignore it until that line is added."
    fi

    # Validate before installing. A syntax error anywhere under sudoers.d makes
    # sudo refuse to run for every user, including root's own recovery path, so
    # the rule is staged in a temp file and only moved into place once it parses.
    local tmp
    tmp=$(mktemp)
    cat > "${tmp}" << EOF
# Managed by the Agent Computer installer. Do not edit by hand.
#
# 'local' execution mode is meant for operating on the host, which an
# unprivileged uid cannot do, so the service user is granted full root.
# Consequence: anyone holding the Agent Computer API token can reach root through
# run_shell_cmd. Guard ${CONFIG_DIR}/token accordingly.
#
# requiretty is cleared because agentcomputer invokes sudo from a non-interactive
# child process with no controlling terminal.
Defaults:${SERVICE_USER} !requiretty
${SERVICE_USER} ALL=(ALL) NOPASSWD: ALL
EOF
    chmod 0440 "${tmp}"

    if ! "${visudo_bin}" -c -f "${tmp}" &> /dev/null; then
        # sudo-rs, which replaced sudo on newer Ubuntu, rejects requiretty.
        sed -i '/^# requiretty is cleared/,/^Defaults:.*!requiretty$/d' "${tmp}"
        if ! "${visudo_bin}" -c -f "${tmp}" &> /dev/null; then
            rm -f "${tmp}"
            print_error "The generated sudoers rule failed validation; refusing to install it."
            exit 1
        fi
    fi

    install -o root -g root -m 0440 "${tmp}" "${SUDOERS_FILE}"
    rm -f "${tmp}"

    print_info "Sudoers rule installed at ${SUDOERS_FILE}"
    print_note "'${SERVICE_USER}' now has passwordless root. The API token is a root-equivalent credential."
}

record_storage_install_state() {
    local path
    FRESH_STORAGE_INSTALL=0
    # A retained account, config, unit, binary, home or state directory makes
    # this an upgrade/reinstall, even when BOTH storage files have disappeared.
    (( ! NATIVE_LAYOUT && ! EXISTING_UNIT )) || return 0
    for path in "$CONFIG_DIR" "$SWAP_DIR" "$HOME_DIR" "$WORKSPACE" "$DATA_DIR" "$KEY_PATH" "$LOG_DIR" \
        "${INSTALL_DIR}/${SERVICE_NAME}" "${NATIVE_INSTALL_DIR}/${SERVICE_NAME}" \
        "${SYSTEMD_DIR}/${SERVICE_NAME}.service" "${NATIVE_SYSTEMD_DIR}/${SERVICE_NAME}.service"; do
        [[ ! -e $path && ! -L $path ]] || return 0
    done
    if id "$SERVICE_USER" &>/dev/null; then return 0; fi
    FRESH_STORAGE_INSTALL=1
}

prepare_storage_directory() (
    umask 077
    unset CDPATH
    local uid gid path parent expected identity created=0
    uid=$(id -u "$SERVICE_USER") && gid=$(id -g "$SERVICE_USER") || return 1
    # Reject links in every component, not only the leaf. No privileged chmod
    # may follow a service-controlled parent into unrelated host files.
    path=$DATA_DIR
    [[ $path == /* && $path != */ && $path != *'/../'* && $path != *'/./'* ]] || return 1
    while [[ $path != / ]]; do
        [[ ! -L $path ]] || { print_error "Refusing symlink in storage path: ${path}."; return 1; }
        path=${path%/*}
        [[ -n $path ]] || path=/
    done
    parent=${DATA_DIR%/*}
    cd -P -- "$parent" || return 1
    [[ $(pwd -P) == "$parent" ]] || return 1
    expected=$DATA_DIR
    path=${DATA_DIR##*/}
    if [[ ! -e $path && ! -L $path ]]; then
        mkdir -m 0700 -- "$DATA_DIR" || return 1
        created=1
    fi
    if [[ ! -d $path || -L $path ]]; then
        print_error "${DATA_DIR} must be a private non-symlink directory."
        return 1
    fi
    identity=$(stat -c '%d:%i' -- "$DATA_DIR") || return 1
    if (( created )) && [[ $(stat -c '%u:%a' -- "$DATA_DIR") != "0:700" ]]; then
        print_error "New storage directory was replaced or has unsafe metadata; refusing to alter it."
        return 1
    fi
    if (( ! created )) && [[ $(stat -c '%u:%g:%a' -- "$DATA_DIR") != "${uid}:${gid}:700" ]]; then
        print_error "${DATA_DIR} must be owned by the actual service UID:GID ${uid}:${gid} with mode 0700; refusing to alter it."
        return 1
    fi
    cd -P -- "$path" || return 1
    [[ $(pwd -P) == "$expected" && $(stat -c '%d:%i' -- .) == "$identity" ]] || return 1
    if (( created )); then
        chown "${uid}:${gid}" -- . && chmod 0700 -- . || return 1
    fi
    [[ $(stat -c '%u:%g:%a' -- .) == "${uid}:${gid}:700" ]] || return 1
)

print_storage_guidance() {
    local command="runuser -u ${SERVICE_USER} -- ${INSTALL_DIR}/${SERVICE_NAME} --database-path ${DATABASE_PATH} --secrets-key-path ${KEY_PATH}"
    echo "Storage is never recreated during an upgrade/reinstall. Use the existing DB/key pair, not a new default location."
    echo "  Stop the service for maintenance. Use the same --database-path and --secrets-key-path as the service."
    echo "  Only for an owner-confirmed never-used fresh instance:"
    echo "    ${command} --init-storage"
    echo "  Only for a confirmed never-used interrupted initial installation, preserve residual files first:"
    echo "    ${command} --recover-storage-init"
    echo "  To import Settings, use the new binary staged outside the installed location, the actual old JSON, and its existing DB/key locations:"
    echo "    runuser -u ${SERVICE_USER} -- /path/to/staged/agentcomputer --database-path EXISTING_DB --secrets-key-path EXISTING_KEY --migrate-settings OLD_CONFIG_PATH"
    echo "  Use --legacy-without-storage only if the owner has verified this legacy instance never used shared storage."
    echo "  For previously used but missing storage, restore a matching DB/key backup; do not initialize an empty replacement."
    echo "  Offline DB backup (keep the key separately, mode 0600):"
    echo "    ${command} --backup-storage DEST"
}

show_unit_property() {
    local property=$1 result
    result=$(systemctl show --all --property="$property" "${SERVICE_NAME}.service") || return 1
    [[ $result == "$property="* ]] || return 1
    printf '%s\n' "${result#*=}"
}

check_install_unit() {
    local state command argv
    EXISTING_UNIT=0
    UNIT_DEFAULT_DATABASE=0
    UNIT_DEFAULT_KEY=0
    if ! state=$(show_unit_property LoadState); then
        print_error "Cannot inspect the installed service unit; no files were replaced."
        return 1
    fi
    if [[ $state == not-found && ! -e ${SYSTEMD_DIR}/${SERVICE_NAME}.service && ! -L ${SYSTEMD_DIR}/${SERVICE_NAME}.service ]]; then
        return 0
    fi
    if [[ $state == loaded ]] &&
       command=$(show_unit_property ExecStart) &&
       [[ $command == *'argv[]='* ]]; then
        argv=${command#*argv[]=}
        argv=${argv%% ;*}
        if [[ $argv == "${INSTALL_DIR}/${SERVICE_NAME} "* &&
              $argv =~ [[:space:]]--database-path([[:space:]]|=)/ &&
              $argv =~ [[:space:]]--secrets-key-path([[:space:]]|=)/ &&
              ! $argv =~ [[:space:]]-{1,2}(c|config|installation-root|init-storage|recover-storage-init|migrate-settings|backup-storage|legacy-without-storage)([[:space:]]|=|$) ]]; then
            EXISTING_UNIT=1
            if [[ $argv =~ (^|[[:space:]])--database-path([[:space:]]|=)"$DATABASE_PATH"([[:space:]]|$) ]]; then
                UNIT_DEFAULT_DATABASE=1
            fi
            if [[ $argv =~ (^|[[:space:]])--secrets-key-path([[:space:]]|=)"$KEY_PATH"([[:space:]]|$) ]]; then
                UNIT_DEFAULT_KEY=1
            fi
            return 0
        fi
    fi
    print_error "Existing service does not use explicit SQLite startup locations for ${INSTALL_DIR}/${SERVICE_NAME}; refusing to replace the running installation."
    echo "  Back up the old JSON, DB and master key, stop the service, and migrate using the staged new binary."
    echo "  Then update ExecStart to use the existing pair, without the legacy config flag, and run systemctl daemon-reload before retrying."
    print_storage_guidance
    return 1
}

storage_residue() {
    local path
    for path in "$DATABASE_PATH" "${DATABASE_PATH}-wal" "${DATABASE_PATH}-shm" "${DATABASE_PATH}-journal" \
        "${DATABASE_PATH}.lock" "${DATABASE_PATH}.initialized" "$KEY_PATH" "${CONFIG_DIR}/token"; do
        if [[ -e $path || -L $path ]]; then
            printf '%s\n' "$path"
            return 0
        fi
    done
    return 1
}

check_retained_storage() {
    (( FRESH_STORAGE_INSTALL )) && return 0
    local pending="${CONFIG_DIR}/init.pending" path
    # Only the application's first-boot marker may authorize an empty retained install.
    if (( EXISTING_UNIT && UNIT_DEFAULT_DATABASE && UNIT_DEFAULT_KEY )) &&
        [[ -f $pending && ! -L $pending ]] && ! storage_residue >/dev/null; then
        return 0
    fi
    local paths=()
    if (( ! EXISTING_UNIT || UNIT_DEFAULT_DATABASE )); then
        paths+=("$DATABASE_PATH" "${DATABASE_PATH}.initialized")
    fi
    if (( ! EXISTING_UNIT || UNIT_DEFAULT_KEY )); then paths+=("$KEY_PATH"); fi
    for path in "${paths[@]}"; do
        if [[ ! -s $path || ! -f $path || -L $path ]]; then
            print_error "Retained storage is missing or unsafe: ${path}. No service start or restart was attempted."
            print_storage_guidance
            return 1
        fi
    done
}

initialize_fresh_storage() (
    umask 077
    if (( ! FRESH_STORAGE_INSTALL )); then
        return 0
    fi
    command -v runuser >/dev/null || { print_error "Fresh storage initialization requires runuser; initialize explicitly as the service owner."; return 1; }
    # Partial state from another attempt is never overwritten. The binary owns
    # exclusive creation, maintenance locking and full DB/key validation.
    local path pending="${CONFIG_DIR}/init.pending"
    if path=$(storage_residue) || { path=$pending; [[ -e $path || -L $path ]]; }; then
        print_error "Storage state appeared during first installation; preserving ${path}."
        print_storage_guidance
        return 1
    fi
    if ! runuser -u "$SERVICE_USER" -- "${INSTALL_DIR}/${SERVICE_NAME}" \
        --database-path "$DATABASE_PATH" --secrets-key-path "$KEY_PATH" --init-storage; then
        print_error "Storage initialization failed. Residual files are preserved; do not retry as a fresh install."
        print_storage_guidance
        return 1
    fi
    print_info "Storage explicitly initialized as ${SERVICE_USER}."
)

stage_first_boot_init() (
    umask 077
    # Same residue guarantee as initialize_fresh_storage: any existing state
    # aborts, so the marker can never authorize over pre-existing data.
    local pending="${CONFIG_DIR}/init.pending" path
    if path=$(storage_residue) || { path=$pending; [[ -e $path || -L $path ]]; }; then
        print_error "Storage state appeared during first installation; preserving ${path}."
        print_storage_guidance
        return 1
    fi
    install -o "$SERVICE_USER" -g "$SERVICE_GROUP" -m 0600 /dev/null "$pending" || {
        print_error "Could not stage ${pending}."
        return 1
    }
    print_info "Storage initialization deferred to first service start (${CONFIG_DIR}/init.pending)."
)

prepare_owned_directory() (
    local directory=$1 owner=$2 permissions=$3 identity
    if [[ -e $directory || -L $directory ]]; then
        [[ -d $directory && ! -L $directory ]] || { print_error "Refusing unsafe directory: ${directory}."; return 1; }
        return 0
    fi
    unset CDPATH
    cd -P -- "${directory%/*}" || return 1
    [[ $(pwd -P) == "${directory%/*}" ]] || return 1
    mkdir -m 0700 -- "${directory##*/}" || return 1
    identity=$(stat -c '%d:%i' -- "${directory##*/}") || return 1
    cd -P -- "${directory##*/}" || return 1
    [[ $(pwd -P) == "$directory" && $(stat -c '%d:%i:%u:%a' -- .) == "${identity}:0:700" ]] || return 1
    chown "$owner" -- . && chmod "$permissions" -- .
)

prepare_service_log_directory() (
    unset CDPATH
    local owner="${SERVICE_USER}:${SERVICE_GROUP}"
    prepare_owned_directory "$LOG_DIR" "$owner" 0750 || return 1
    # Earlier installers could leave root:root 0700 behind; never chown its contents.
    if [[ $(stat -c '%u:%g:%a' -- "$LOG_DIR") == 0:0:700 ]]; then
        trusted_log_parent "${LOG_DIR%/*}" &&
            cd -P -- "$LOG_DIR" && [[ $(pwd -P) == "$LOG_DIR" ]] &&
            [[ $(stat -c '%u:%g:%a' -- .) == 0:0:700 ]] &&
            chown "$owner" -- . && chmod 0750 -- . || {
                print_error "Cannot safely repair legacy log directory ${LOG_DIR}."
                return 1
            }
        print_info "Repaired legacy log directory: ${LOG_DIR}"
    fi
    if ! runuser -u "$SERVICE_USER" -- /bin/bash -c '[[ -x $1 && -w $1 ]]' bash "$LOG_DIR"; then
        print_error "${SERVICE_USER} cannot traverse and write ${LOG_DIR}; check the directory permissions."
        return 1
    fi
)

prepare_runtime_directories() {
    local metadata directory owner permissions service_uid service_gid
    service_gid=$(id -g "$SERVICE_USER") || return 1

    if [[ ! -e $SWAP_DIR && ! -L $SWAP_DIR ]]; then
        mkdir -m 0700 -- "$SWAP_DIR" || return 1
    fi
    if [[ ! -d $SWAP_DIR || -L $SWAP_DIR ]]; then
        print_error "${SWAP_DIR} must be a root-owned, non-symlink directory."
        return 1
    fi
    metadata=$(stat -c '%u:%g:%a' -- "$SWAP_DIR") || return 1
    case "$metadata" in
        "0:0:700"|"0:${service_gid}:710") ;;
        *)
            print_error "${SWAP_DIR} must be root:root 0700 or root:${SERVICE_GROUP} 0710; refusing to change it."
            return 1
            ;;
    esac
    # configure_swap may have just created this root-owned parent. Leave an
    # already provisioned parent alone.
    if [[ $metadata == 0:0:700 ]]; then
        chown "root:${SERVICE_GROUP}" -- "$SWAP_DIR" || return 1
        chmod 0710 -- "$SWAP_DIR" || return 1
    fi

    prepare_owned_directory "$COMPUTER_STATE_DIR" "${SERVICE_USER}:${SERVICE_GROUP}" 0700 || return 1

    service_uid=$(id -u "$SERVICE_USER") || return 1
    for directory in "$EXECUTION_SPECS_DIR" "$EXECUTION_STATE_DIR" "$EXECUTION_RUNTIME_DIR"; do
        if [[ $directory == "$EXECUTION_SPECS_DIR" ]]; then
            owner="root:${SERVICE_GROUP}" permissions=0710
            metadata="0:${service_gid}:710"
        else
            owner="${SERVICE_USER}:${SERVICE_GROUP}" permissions=0700
            metadata="${service_uid}:${service_gid}:700"
        fi
        prepare_owned_directory "$directory" "$owner" "$permissions" || return 1
        if [[ $(stat -c '%u:%g:%a' -- "$directory") != "$metadata" ]]; then
            print_error "Unsafe execution directory ${directory}; refusing to alter its owner or mode."
            return 1
        fi
    done

    for directory in "$HOME_DIR" "$WORKSPACE" "$DOWNLOADS_DIR"; do
        prepare_owned_directory "$directory" "${SERVICE_USER}:${SERVICE_GROUP}" 0750 || return 1
    done
    print_info "Computer state directory: ${COMPUTER_STATE_DIR}"
    print_info "Workspace directory: ${WORKSPACE}"
}

install_files() {
    print_info "Installing files..."
    check_confine_payload || return 1

    if [[ -L $CONFIG_DIR || ( -e $CONFIG_DIR && ! -d $CONFIG_DIR ) ]]; then
        print_error "Refusing unsafe configuration/key directory: ${CONFIG_DIR}."
        return 1
    fi
    check_retained_storage || return 1
    prepare_owned_directory "$CONFIG_DIR" "${SERVICE_USER}:${SERVICE_GROUP}" 0700 || return 1

    prepare_runtime_directories || return 1
    if (( FRESH_STORAGE_INSTALL )); then
        prepare_storage_directory || return 1
    fi

    # Binary. Staged next to the target and renamed into place, never copied
    # over directly: the target may be a running executable, which the kernel
    # refuses to write (ETXTBSY). rename leaves the old inode to the live
    # process, so this also works while the service is running.
    install -m 755 "./${SERVICE_NAME}" "${INSTALL_DIR}/${SERVICE_NAME}.new" || return 1
    mv -f "${INSTALL_DIR}/${SERVICE_NAME}.new" "${INSTALL_DIR}/${SERVICE_NAME}" || return 1
    print_info "Binary installed to ${INSTALL_DIR}/${SERVICE_NAME}"

    # Honor helper overrides even when sourced without layout selection.
    if [[ -f ./confine ]]; then
        local helper_dir="${CONFINE_DIR:-$INSTALL_DIR}" binary
        mkdir -p "${helper_dir}" || return 1
        for binary in confine-helper confine; do
            install -m 755 "./${binary}" "${helper_dir}/${binary}.new" || return 1
        done
        for binary in confine-helper confine; do
            mv -f "${helper_dir}/${binary}.new" "${helper_dir}/${binary}" || return 1
        done
        print_info "Isolation tool and helper installed to ${helper_dir}"
    fi

    print_info "Files installation completed."
}

create_systemd_service() {
    if (( EXISTING_UNIT )); then
        print_info "Keeping the existing SQLite service unit and its startup locations."
        return 0
    fi
    print_info "Creating systemd service..."

    (set -o noclobber; cat > "${SYSTEMD_DIR}/${SERVICE_NAME}.service") << EOF
[Unit]
Description=Agent Computer - MCP execution service for AI agents
After=network-online.target docker.service
Wants=network-online.target

[Service]
# Use the legacy placement and spelling so systemd 219 also enforces the limit.
StartLimitInterval=300
StartLimitBurst=5
Type=simple
User=${SERVICE_USER}
Group=${SERVICE_GROUP}
UMask=0077
ExecStart=${INSTALL_DIR}/${SERVICE_NAME} --database-path ${DATABASE_PATH} --secrets-key-path ${KEY_PATH} --managed-restart
Restart=always
RestartSec=5
KillMode=process
StandardOutput=journal
StandardError=journal
SyslogIdentifier=${SERVICE_NAME}

[Install]
WantedBy=multi-user.target
EOF
    [[ $? == 0 ]] || return 1

    print_info "Systemd service created at ${SYSTEMD_DIR}/${SERVICE_NAME}.service"
}

create_logrotate_config() {
    if (( NATIVE_LAYOUT )) && [[ -e "${LOGROTATE_DIR}/${SERVICE_NAME}" ||
                                -L "${LOGROTATE_DIR}/${SERVICE_NAME}" ]]; then
        print_info "Keeping native logrotate config at ${LOGROTATE_DIR}/${SERVICE_NAME}"
        return
    fi
    if [[ ! -d "${LOGROTATE_DIR}" ]]; then
        print_note "logrotate not found (${LOGROTATE_DIR} missing), skipping log rotation setup"
        return
    fi

    print_info "Configuring log rotation..."

    # copytruncate is used (instead of create) because agentcomputer keeps the log
    # file descriptor open and does not reopen logs on rotation.
    cat > "${LOGROTATE_DIR}/${SERVICE_NAME}" << EOF
${LOG_DIR}/*.log {
    missingok
    notifempty
    rotate 7
    daily
    compress
    delaycompress
    copytruncate
}
EOF
    chmod 644 "${LOGROTATE_DIR}/${SERVICE_NAME}"

    print_info "Logrotate config created at ${LOGROTATE_DIR}/${SERVICE_NAME}"
}

wait_for_service() {
    local attempt pid previous= stable=0
    # Type=simple can report active before the process finishes checking storage.
    for (( attempt=0; attempt<15; attempt++ )); do
        pid=
        if [[ $(show_unit_property ActiveState) == active ]]; then
            pid=$(show_unit_property MainPID) || return 1
        fi
        if [[ $pid =~ ^[1-9][0-9]*$ && $pid == "$previous" ]]; then
            stable=$((stable + 1))
            if (( stable >= 3 )); then return 0; fi
        else
            stable=0
        fi
        previous=$pid
        sleep 1 || return 1
    done
    return 1
}

configure_service() {
    local action=start
    systemctl daemon-reload || return 1
    if (( ! EXISTING_UNIT )); then
        systemctl enable "$SERVICE_NAME" || return 1
    fi
    if (( DEFER_STORAGE_INIT )); then return 0; fi

    if (( EXISTING_UNIT )) && systemctl is-active --quiet "$SERVICE_NAME"; then
        action=restart
    fi
    print_info "Requesting systemctl ${action} ${SERVICE_NAME}..."
    if ! systemctl "$action" "$SERVICE_NAME" || ! wait_for_service; then
        print_error "Service did not stay active after ${action}. Existing storage was not reset."
        echo "  Check: journalctl -u ${SERVICE_NAME} -n 50 --no-pager"
        return 1
    fi
}

print_post_install() {
    echo ""
    if (( DEFER_STORAGE_INIT )); then
        echo -e "${GREEN}Agent Computer installed for image distribution (not started).${NC}"
        echo "Image mode: storage and token are created on the first service start."
        echo "Do not start the service before sealing this machine into an image."
    else
        echo -e "${GREEN}Agent Computer installed; the systemd service is active.${NC}"
        echo ""
        echo "  Console (default): http://<server-ip>:8080/admin"
        echo "  Docs (default):    http://<server-ip>:8080/docs/"
        echo "  Token (default):   cat ${CONFIG_DIR}/token"
        echo ""
        echo "The API token is a root-equivalent credential. Keep it secret."
    fi
    echo ""
    if [[ -n $INSTALL_LOG ]]; then
        echo "Install log: ${INSTALL_LOG} (re-run with --debug for verbose output)"
    fi
    echo ""
}

uninstall() {
    print_info "Uninstalling ${SERVICE_NAME}..."

    systemctl stop "${SERVICE_NAME}" 2>/dev/null || true
    # Native administrator unit aliases would be removed by systemctl disable.
    if (( NATIVE_LAYOUT )) && [[ -e "${ADMIN_SYSTEMD_DIR}/${SERVICE_NAME}.service" ||
                                -L "${ADMIN_SYSTEMD_DIR}/${SERVICE_NAME}.service" ]]; then
        print_warn "Preserving administrator unit ${ADMIN_SYSTEMD_DIR}/${SERVICE_NAME}.service and its enablement."
    else
        systemctl disable "${SERVICE_NAME}" 2>/dev/null || true
    fi

    rm -f "${SYSTEMD_DIR}/${SERVICE_NAME}.service"
    rm -f "${INSTALL_DIR}/${SERVICE_NAME}"
    rm -f "${CONFINE_DIR:-$INSTALL_DIR}/confine" "${CONFINE_DIR:-$INSTALL_DIR}/confine-helper"
    rm -f "${LOGROTATE_DIR}/${SERVICE_NAME}"
    rm -f "${SUDOERS_FILE}"
    rm -f "${CONFIG_DIR}/init.pending"

    systemctl daemon-reload

    print_info "Uninstallation complete."
    print_warn "User '${SERVICE_USER}', shared database, key and directories were NOT removed."
    print_warn "Preserve ${DATA_DIR} and ${KEY_PATH} and their backups; deleting them loses shared business data and Secret values."
    print_warn "To fully remove: userdel -r ${SERVICE_USER} && rm -rf ${CONFIG_DIR} ${LOG_DIR}"
    print_warn "Swap, its ownership record/fstab entry, and ${SWAPPINESS_FILE} are intentionally retained."
    print_warn "Administrator: inspect ${SWAP_FILE} and global swappiness before manual removal/restoration."
    print_warn "No swapoff is performed: disabling active swap online can cause OOM."
}

show_status() {
    echo ""
    echo "============================================="
    echo -e "${GREEN}Agent Computer Service Status${NC}"
    echo "============================================="
    echo ""

    if [[ -f "${INSTALL_DIR}/${SERVICE_NAME}" ]]; then
        print_info "Binary: ${INSTALL_DIR}/${SERVICE_NAME} [INSTALLED]"
        local version=$("${INSTALL_DIR}/${SERVICE_NAME}" -v 2>/dev/null | head -1 || echo "unknown")
        echo "         Version: ${version}"
    else
        print_warn "Binary: ${INSTALL_DIR}/${SERVICE_NAME} [NOT INSTALLED]"
    fi
    echo ""

    if id "${SERVICE_USER}" &>/dev/null; then
        print_info "User: ${SERVICE_USER} [EXISTS] UID:GID $(id -u "${SERVICE_USER}"):$(id -g "${SERVICE_USER}") (expected ${SERVICE_UID}:${SERVICE_GID})"
        if id -nG "${SERVICE_USER}" | grep -qw docker 2>/dev/null; then
            echo "         Docker group: YES"
        else
            echo "         Docker group: NO"
        fi
    else
        print_warn "User: ${SERVICE_USER} [NOT CREATED]"
    fi
    echo ""

    if [[ -f "${SUDOERS_FILE}" ]]; then
        print_info "Sudoers: ${SUDOERS_FILE} [INSTALLED] (passwordless root)"
    else
        print_warn "Sudoers: ${SUDOERS_FILE} [NOT INSTALLED]"
    fi
    echo ""

    print_info "Storage locations (from the loaded service unit):"
    systemctl show --property=ExecStart "${SERVICE_NAME}.service" 2>/dev/null || true
    echo ""

    echo "Service Status:"
    echo "----------------------------------------------"
    if systemctl is-enabled "${SERVICE_NAME}" &>/dev/null; then
        print_info "Enabled: YES (starts on boot)"
    else
        print_warn "Enabled: NO (does not start on boot)"
    fi

    if systemctl is-active "${SERVICE_NAME}" &>/dev/null; then
        print_info "Active: YES (running)"
    else
        print_warn "Active: NO (not running)"
    fi
    echo ""

    echo "Detailed Status:"
    echo "----------------------------------------------"
    systemctl status "${SERVICE_NAME}" --no-pager 2>/dev/null || print_warn "Service not found"
    echo ""

    if systemctl is-active "${SERVICE_NAME}" &>/dev/null; then
        echo "Recent Logs (last 10 lines):"
        echo "----------------------------------------------"
        journalctl -u "${SERVICE_NAME}" -n 10 --no-pager 2>/dev/null || true
    fi
    echo ""
}

show_help() {
    echo "Agent Computer Installation Script"
    echo ""
    echo "Usage: $0 [install|uninstall|status|help] [options]"
    echo ""
    echo "Commands:"
    echo "  install   - Install and start by default; reinstall keeps existing SQLite, key and Token"
    echo "  uninstall - Stop service, remove binary and sudoers rule (requires root)"
    echo "  status    - Show service and user status"
    echo ""
    echo "Options (after '--' in the self-extracting installer):"
    echo "  --yes        - Take the first option at every question: set up docker mode"
    echo "                 (Docker, swap, docker image) and install bubblewrap."
    echo "                 Suitable for unattended runs."
    echo "  --no-docker  - Skip docker mode: no Docker and no swap changes. Commands"
    echo "                 run on this host only and no question is asked about Docker."
    echo "  --no-init-storage - On a fresh image builder, enable the service for boot"
    echo "                 without starting it or initializing storage. Each instance"
    echo "                 creates its own database, master key and Token on first start."
    echo "  --debug      - Print every installation step. By default only results,"
    echo "                 actionable warnings and errors are shown; details are"
    echo "                 recorded in ${INSTALL_LOG_PATH}."
    echo ""
    echo "Without a terminal and without --yes, nothing is installed and commands run"
    echo "on this host only. An existing Docker installation is never reconfigured."
    echo ""
    echo "Storage: a provably fresh installation explicitly runs --init-storage as the service user,"
    echo "unless --no-init-storage defers it to the first service start."
    print_storage_guidance
    echo ""
    echo "Host-wide swap and vm.swappiness (only when docker mode is set up; best effort;"
    echo "never blocks install/upgrade):"
    echo "  Only when the host has no active swap, create ${SWAP_FILE} sized"
    echo "  min(RAM rounded up to GiB, $((SWAP_MAX_MB / 1024)) GiB), shrunk to leave max(1 GiB, 10% of"
    echo "  filesystem) free, skipped below $((SWAP_MIN_MB / 1024)) GiB; ext*/xfs only."
    echo "  An existing Agent Computer swapfile is kept as is: never overwritten or resized."
    echo "  Each such install sets global vm.swappiness=${SWAPPINESS} and persists it in ${SWAPPINESS_FILE}."
    echo "Uninstall preserves swap, fstab and swappiness; administrator maintenance is required."
    echo ""
    print_memory_guidance
    echo ""
    echo "The installer creates a dedicated 'agentcomputer' system user and grants it"
    echo "passwordless sudo, so the API token is a root-equivalent credential."
    echo "The user and group use fixed UID:GID ${SERVICE_UID}:${SERVICE_GID} to match docker images."
    echo "The unit applies no systemd isolation; confinement is set by execution.mode."
    echo ""
}

main() {
    if [[ ${1:-} == archive ]]; then
    # makeself passes its fixed script arguments before user arguments.
        shift
        if (( $# == 0 )); then set -- install; fi
    fi
    # Options are accepted beside any command. Reject everything before root
    # checks, installation or restarts.
    local command="" option options_seen=0
    for option in "$@"; do
        case $option in
            --yes) ASSUME_YES=1; options_seen=1 ;;
            --no-docker) SKIP_DOCKER=1; options_seen=1 ;;
            --no-init-storage) DEFER_STORAGE_INIT=1; options_seen=1 ;;
            --debug) DEBUG=1; options_seen=1 ;;
            --*)
                print_error "Unknown option: ${option}"
                return 1
                ;;
            *)
                if [[ -n $command ]]; then
                    print_error "Choose one command; the only options are --yes, --no-docker, --no-init-storage and --debug."
                    return 1
                fi
                command=$option
                ;;
        esac
    done
    # Options without a command select the default install, like no arguments.
    if [[ -z $command ]] && (( $# == 0 || options_seen )); then command=install; fi
    set -- "${command:-}"
    case "${1:-}" in
        install|uninstall|status) select_install_layout ;;
    esac
    if (( DEFER_STORAGE_INIT )) && [[ $1 != install ]]; then
        print_error "--no-init-storage applies to install only."
        return 1
    fi
    case "${1:-}" in
        install)
            check_root
            check_dependencies
            check_service_account
            check_install_unit || return 1
            record_storage_install_state
            open_install_log
            trap 'rc=$?; if (( rc != 0 )) && [[ -n $INSTALL_LOG ]]; then echo "Installation failed. Details: ${INSTALL_LOG} (re-run with --debug for verbose output)." >&2; fi' EXIT
            if (( DEFER_STORAGE_INIT && ! FRESH_STORAGE_INSTALL )); then
                print_error "--no-init-storage requires a provably fresh machine; an existing installation keeps its storage."
                return 1
            fi
            prepare_execution_modes || return 1
            create_user
            prepare_service_log_directory || return 1
            configure_sudoers
            install_files || return 1
            if (( DEFER_STORAGE_INIT )); then
                stage_first_boot_init || return 1
            else
                initialize_fresh_storage || return 1
            fi
            create_systemd_service || return 1
            create_logrotate_config
            configure_service || return 1
            print_post_install
            ;;
        uninstall)
            check_root
            uninstall
            ;;
        status)
            show_status
            ;;
        -h|--help|help)
            show_help
            ;;
        *)
            show_help
            exit 1
            ;;
    esac
}

if [[ ${BASH_SOURCE[0]} == "$0" ]]; then
    main "$@"
fi
