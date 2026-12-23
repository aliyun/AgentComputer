#!/bin/sh

SERVICE_USER=agentcomputer
SERVICE_GROUP=agentcomputer
SERVICE_UID=2000
SERVICE_GID=2000
HOME_DIR=/home/agentcomputer
CONFIG_DIR=/etc/agentcomputer
LOG_DIR=/var/log/agentcomputer
STATE_DIR=/var/lib/agentcomputer
WORKSPACE=/home/agentcomputer/workspace
COMPUTER_STATE_DIR=/var/lib/agentcomputer/computer
DATA_DIR=/var/lib/agentcomputer/data
DATABASE_PATH=$DATA_DIR/agentcomputer.db
KEY_PATH=$CONFIG_DIR/secrets.key
EXECUTION_SPECS_DIR=/var/lib/agentcomputer/execution-specs
EXECUTION_STATE_DIR=/var/lib/agentcomputer/execution-specs/state
EXECUTION_RUNTIME_DIR=/var/lib/agentcomputer/execution-specs/runtime

native_fail() {
    printf 'AgentComputer: %s\n' "$*" >&2
    return 1
}

native_check_account() {
    if entry=$(getent passwd "$SERVICE_USER"); then
        IFS=: read -r name password uid gid gecos home shell <<EOF
$entry
EOF
        [ "$uid:$gid" = "$SERVICE_UID:$SERVICE_GID" ] &&
            [ "$home" = "$HOME_DIR" ] &&
            { [ "$shell" = /usr/sbin/nologin ] || [ "$shell" = /sbin/nologin ]; } ||
            { native_fail "existing $SERVICE_USER account must use $SERVICE_UID:$SERVICE_GID, $HOME_DIR and nologin; migrate it manually"; return 1; }
    fi
    if entry=$(getent passwd "$SERVICE_UID"); then
        [ "${entry%%:*}" = "$SERVICE_USER" ] ||
            { native_fail "UID $SERVICE_UID belongs to ${entry%%:*}"; return 1; }
    fi
    if entry=$(getent group "$SERVICE_GROUP"); then
        IFS=: read -r name password gid members <<EOF
$entry
EOF
        [ "$gid" = "$SERVICE_GID" ] ||
            { native_fail "group $SERVICE_GROUP must use GID $SERVICE_GID"; return 1; }
    fi
    if entry=$(getent group "$SERVICE_GID"); then
        [ "${entry%%:*}" = "$SERVICE_GROUP" ] ||
            { native_fail "GID $SERVICE_GID belongs to ${entry%%:*}"; return 1; }
    fi
}

native_check_directory() {
    if [ -e "$1" ] || [ -L "$1" ]; then
        [ -d "$1" ] && [ ! -L "$1" ] ||
            { native_fail "$1 must be a non-symlink directory"; return 1; }
        metadata=$(stat -c '%u:%g' -- "$1") || return 1
        case "$metadata" in
            0:0|0:"$SERVICE_GID"|"$SERVICE_UID:$SERVICE_GID") ;;
            *) native_fail "$1 has unexpected owner $metadata"; return 1 ;;
        esac
    fi
}

native_check_private_directory() {
    if [ -e "$1" ] || [ -L "$1" ]; then
        [ -d "$1" ] && [ ! -L "$1" ] ||
            { native_fail "$1 must be a private non-symlink directory"; return 1; }
        [ "$(stat -c '%u:%g:%a' -- "$1")" = "$SERVICE_UID:$SERVICE_GID:700" ] ||
            { native_fail "$1 must be owned by $SERVICE_UID:$SERVICE_GID with mode 0700; refusing to alter it"; return 1; }
    fi
}

native_check_paths() {
    native_check_private_directory "$DATA_DIR" || return 1
    for directory in "$CONFIG_DIR" "$HOME_DIR" "$WORKSPACE" "$WORKSPACE/downloads" \
        "$LOG_DIR" "$STATE_DIR" "$COMPUTER_STATE_DIR" "$EXECUTION_SPECS_DIR" \
        "$EXECUTION_STATE_DIR" "$EXECUTION_RUNTIME_DIR"; do
        native_check_directory "$directory" || return 1
    done
    for directory in "$EXECUTION_SPECS_DIR" "$EXECUTION_STATE_DIR" "$EXECUTION_RUNTIME_DIR"; do
        if [ -e "$directory" ]; then
            metadata=$(stat -c '%u:%g:%a' -- "$directory") || return 1
            if [ "$directory" = "$EXECUTION_SPECS_DIR" ]; then
                case "$metadata" in
                    0:0:700|0:"$SERVICE_GID":710) ;;
                    *) native_fail "unsafe execution parent directory $directory"; return 1 ;;
                esac
            else
                case "$metadata" in
                    0:0:700|"$SERVICE_UID:$SERVICE_GID":700) ;;
                    *) native_fail "unsafe private execution directory $directory"; return 1 ;;
                esac
            fi
        fi
    done
}

native_check_sqlite_cutover() (
    # Check before unpacking: the previous RPM can still request a restart from
    # its own postun. The package must not replace a legacy unit blindly.
    default_exec='ExecStart=/usr/bin/agentcomputer --database-path /var/lib/agentcomputer/data/agentcomputer.db --secrets-key-path /etc/agentcomputer/secrets.key'
    cutover=0
    for unit in /usr/lib/systemd/system/agentcomputer.service /lib/systemd/system/agentcomputer.service; do
        if [ -f "$unit" ] && ! grep -Fxq -e "$default_exec" -e "$default_exec --managed-restart" "$unit"; then
            cutover=1
        fi
    done
    for unit in /etc/systemd/system/agentcomputer.service /etc/systemd/system/agentcomputer.service.d/*.conf; do
        if [ -f "$unit" ] && grep -Eq '^[[:blank:]]*ExecStart=.*[[:blank:]]-{1,2}(c|config)([[:blank:]=]|$)' "$unit"; then
            cutover=1
        fi
    done
    [ "$cutover" = 1 ] || exit 0

    # In a chroot or when systemd cannot confirm the cutover, refuse rather than
    # unpacking a new unit that would select a different pair on the next boot.
    if state=$(systemctl show --property=ActiveState --value agentcomputer.service) && [ "$state" = inactive ] &&
        fragment=$(systemctl show --property=FragmentPath --value agentcomputer.service) &&
        dropins=$(systemctl show --property=DropInPaths --value agentcomputer.service) &&
        command=$(systemctl show --property=ExecStart --value agentcomputer.service); then
        argv=${command#*argv\[\]=}
        argv=${argv%% ;*}
        case "$fragment $dropins" in
            /etc/systemd/system/agentcomputer.service\ *|*' /etc/systemd/system/agentcomputer.service.d/'*)
                case "$argv" in
                    /usr/bin/agentcomputer\ *)
                        if printf '%s\n' "$argv" | grep -Eq '[[:blank:]]--database-path[[:blank:]=]/' &&
                           printf '%s\n' "$argv" | grep -Eq '[[:blank:]]--secrets-key-path[[:blank:]=]/' &&
                           ! printf '%s\n' "$argv" | grep -Eq '[[:blank:]]-{1,2}(c|config|installation-root|init-storage|recover-storage-init|migrate-settings|backup-storage|legacy-without-storage)([[:blank:]=]|$)'; then
                            exit 0
                        fi ;;
                esac ;;
        esac
    fi
    native_fail 'legacy/custom unit detected; stop agentcomputer, preserve the old JSON and matching DB/key backups, and migrate using the staged new binary before upgrading.' || :
    native_fail 'Set ExecStart in a persistent /etc/systemd/system/agentcomputer.service.d/ override to /usr/bin/agentcomputer with the existing --database-path and --secrets-key-path, run systemctl daemon-reload, then rerun the package transaction.'
)

native_create_account() {
    native_check_account || return 1
    if ! getent group "$SERVICE_GROUP" >/dev/null; then
        groupadd --system -g "$SERVICE_GID" "$SERVICE_GROUP" || return 1
    fi
    if ! getent passwd "$SERVICE_USER" >/dev/null; then
        useradd --system -u "$SERVICE_UID" -g "$SERVICE_GROUP" --no-create-home \
            --home-dir "$HOME_DIR" --shell /usr/sbin/nologin "$SERVICE_USER" || return 1
    fi
}

native_initialize_directory() (
    unset CDPATH
    path=$1 owner=$2 mode=$3 private=${4:-0} created=0
    name=${path##*/} remaining=${path%/*}
    remaining=${remaining#/} links=0
    cd -P / || exit 1
    while [ -n "$remaining" ]; do
        component=${remaining%%/*}
        if [ "$component" = "$remaining" ]; then
            remaining=
        else
            remaining=${remaining#*/}
        fi
        case "$component" in
            ''|.) continue ;;
            ..) cd -P .. || exit 1; continue ;;
        esac
        parent=$(pwd -P) || exit 1
        expected="${parent%/}/$component"
        if [ -L "$component" ]; then
            if [ "$private" = 1 ]; then
                native_fail "refusing parent symlink in private storage path $expected"
                exit 1
            fi
            metadata=$(stat -c '%u:%a' -- .) || exit 1
            parent_uid=${metadata%%:*} parent_mode=${metadata#*:}
            # Only an administrator-controlled parent link may redirect traversal.
            if [ "$(stat -c '%u' -- "$component")" != 0 ] ||
                [ "$parent_uid" != 0 ] || [ "$((0$parent_mode & 0022))" != 0 ]; then
                native_fail "refusing untrusted parent link $expected"
                exit 1
            fi
            links=$((links + 1))
            [ "$links" -le 40 ] || { native_fail "too many parent links in $path"; exit 1; }
            target=$(readlink -- "$component") || exit 1
            case "$target" in
                /*) cd -P / || exit 1; target=${target#/} ;;
            esac
            remaining="$target${remaining:+/$remaining}"
        else
            cd -P -- "$component" || exit 1
            [ "$(pwd -P)" = "$expected" ] || { native_fail "refusing redirected directory $expected"; exit 1; }
        fi
    done
    parent=$(pwd -P) || exit 1
    expected="${parent%/}/$name"
    umask 077
    if [ ! -e "$name" ] && [ ! -L "$name" ]; then
        mkdir -m "$mode" -- "$name" || exit 1
        created=1
    fi
    native_check_directory "$name" || exit 1
    if [ "$private" = 1 ]; then
        identity=$(stat -c '%d:%i' -- "$name") || exit 1
        if [ "$created" = 0 ]; then
            native_check_private_directory "$name" || exit 1
        fi
    fi
    cd -P -- "$name" || exit 1
    [ "$(pwd -P)" = "$expected" ] || { native_fail "refusing redirected directory $path"; exit 1; }
    if [ "$private" = 1 ]; then
        [ "$(stat -c '%d:%i' -- .)" = "$identity" ] ||
            { native_fail "storage directory identity changed: $path"; exit 1; }
        if [ "$created" = 0 ]; then native_check_private_directory . || exit 1; fi
    fi
    # Ownership and permissions of retained resources are not rewritten.
    [ "$created" = 1 ] || exit 0
    chown "$owner" . && chmod "$mode" . || exit 1
    if [ "$private" = 1 ]; then native_check_private_directory . || exit 1; fi
)

native_initialize() {
    native_check_paths && native_create_account || return 1
    native_initialize_directory "$CONFIG_DIR" "$SERVICE_USER:$SERVICE_GROUP" 0700 &&
        native_initialize_directory "$HOME_DIR" "$SERVICE_USER:$SERVICE_GROUP" 0750 &&
        native_initialize_directory "$WORKSPACE" "$SERVICE_USER:$SERVICE_GROUP" 0750 &&
        native_initialize_directory "$WORKSPACE/downloads" "$SERVICE_USER:$SERVICE_GROUP" 0750 &&
        native_initialize_directory "$LOG_DIR" "$SERVICE_USER:$SERVICE_GROUP" 0750 &&
        native_initialize_directory "$STATE_DIR" "root:$SERVICE_GROUP" 0710 &&
        native_initialize_directory "$COMPUTER_STATE_DIR" "$SERVICE_USER:$SERVICE_GROUP" 0700 &&
        native_initialize_directory "$DATA_DIR" "$SERVICE_USER:$SERVICE_GROUP" 0700 1 &&
        native_initialize_directory "$EXECUTION_SPECS_DIR" "root:$SERVICE_GROUP" 0710 &&
        native_initialize_directory "$EXECUTION_STATE_DIR" "$SERVICE_USER:$SERVICE_GROUP" 0700 &&
        native_initialize_directory "$EXECUTION_RUNTIME_DIR" "$SERVICE_USER:$SERVICE_GROUP" 0700 || return 1
    printf '%s\n' 'Agent Computer installed; the package does not initialize missing storage or start a new service.'
    printf '%s\n' 'Only for an owner-confirmed never-used fresh instance, before enabling the service:'
    printf '  runuser -u agentcomputer -- /usr/bin/agentcomputer --database-path %s --secrets-key-path %s --init-storage\n' "$DATABASE_PATH" "$KEY_PATH"
    printf '%s\n' 'Use the same DB/key pair as ExecStart for --recover-storage-init (confirmed never-used only), --backup-storage DEST, or --migrate-settings OLD_CONFIG_PATH.'
    printf '%s\n' 'Use --legacy-without-storage only after owner verification that the legacy installation never used shared storage.'
    printf '%s\n' 'For previously used storage, restore matching DB/key backups; missing files are never proof of a fresh install.'
    printf '%s\n' 'After storage validation: systemctl enable --now agentcomputer. Manage business settings in the Admin Console.'
    printf '%s\n' 'No host-wide memory or privilege settings were changed by this package.'
}
