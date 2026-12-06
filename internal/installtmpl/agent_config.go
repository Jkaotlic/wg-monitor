package installtmpl

// AgentConfigWriteScript publishes the config supplied on stdin. The caller
// sets CONFIG to the destination and may set CONFIG_BYTES for a length check
// or CONFIG_BACKUP to a label for a private copy of the previous config.
const AgentConfigWriteScript = `(
    set -eu
    umask 077
    if [ -d "$CONFIG" ]; then
        echo 'Agent config path is a directory' >&2
        exit 1
    fi
    config_tmp=$(mktemp "$CONFIG.XXXXXX")
    config_backup=''
    trap 'rm -f "$config_tmp"; if [ -n "$config_backup" ]; then rm -f "$config_backup"; fi' EXIT
    trap 'exit 1' HUP INT TERM
    chmod 600 "$config_tmp"
    cat > "$config_tmp"
    if [ -n "${CONFIG_BYTES:-}" ] && [ "$(wc -c < "$config_tmp")" -ne "$CONFIG_BYTES" ]; then
        echo 'Agent config upload was incomplete' >&2
        exit 1
    fi
    if [ -n "${CONFIG_BACKUP:-}" ] && [ -f "$CONFIG" ]; then
        config_backup=$(mktemp "$CONFIG.bak-$CONFIG_BACKUP-$(date +%Y%m%d%H%M%S).XXXXXX")
        chmod 600 "$config_backup"
        cat "$CONFIG" > "$config_backup"
        config_backup=''
    fi
    mv -f "$config_tmp" "$CONFIG"
)`
