package installtmpl

// EntwarePathExport prepends Entware binaries (/opt/sbin, /opt/bin) to PATH so
// Entware curl or wget-ssl take precedence over BusyBox /bin/wget (which lacks
// HTTPS on Keenetic firmware). Safe under `set -eu` even when PATH is unset.
const EntwarePathExport = `PATH="/opt/sbin:/opt/bin:${PATH:-/usr/sbin:/usr/bin:/sbin:/bin}"
export PATH`

// FetchScript defines POSIX sh download helpers (`wget_lacks_https`,
// `install_https_downloader`, `fetch_once`, `fetch`) for router bootstrap and
// manual install scripts. When only BusyBox wget without TLS is available on an
// https:// URL, it attempts to install curl (then wget-ssl) via Entware opkg
// and retries the download once.
const FetchScript = `wget_lacks_https() {
    case "$1" in
        *"not an http or ftp url"*|*"HTTPS support not compiled in"*|*"Unsupported scheme"*|*"SSL support not compiled in"*) return 0 ;;
        *) return 1 ;;
    esac
}

install_https_downloader() {
    command -v opkg >/dev/null 2>&1 || return 1
    echo "Installing HTTPS downloader via opkg..."
    opkg update >/dev/null 2>&1 || true
    if opkg install curl; then
        hash -r 2>/dev/null || true
        if command -v curl >/dev/null 2>&1; then
            return 0
        fi
    fi
    if opkg install wget-ssl; then
        hash -r 2>/dev/null || true
        if command -v wget-ssl >/dev/null 2>&1 || command -v wget >/dev/null 2>&1; then
            return 0
        fi
    fi
    return 1
}

fetch_once() {
    url=$1
    dst=$2
    _werr=
    if command -v curl >/dev/null 2>&1; then
        if _werr=$(curl -fsSL "$url" -o "$dst" 2>&1); then return 0; else return $?; fi
    elif command -v wget-ssl >/dev/null 2>&1; then
        if _werr=$(wget-ssl -q "$url" -O "$dst" 2>&1); then return 0; else return $?; fi
    elif command -v wget >/dev/null 2>&1; then
        if _werr=$(wget -q "$url" -O "$dst" 2>&1); then return 0; else return $?; fi
    else
        return 127
    fi
}

fetch() {
    url=$1
    dst=$2
    if fetch_once "$url" "$dst"; then
        return 0
    else
        _rc=$?
    fi
    _need_https=0
    if [ "$_rc" -eq 127 ]; then
        _need_https=1
    elif wget_lacks_https "$_werr"; then
        case "$url" in
            https://*) _need_https=1 ;;
        esac
    fi
    if [ "$_need_https" -eq 1 ]; then
        rm -f "$dst"
        if install_https_downloader; then
            if fetch_once "$url" "$dst"; then
                return 0
            else
                _rc=$?
            fi
            if [ "$_rc" -eq 127 ] || wget_lacks_https "$_werr"; then
                [ -z "$_werr" ] || echo "$_werr" >&2
                echo "HTTPS downloader (curl/wget-ssl) unavailable" >&2
                exit 12
            fi
            [ -z "$_werr" ] || echo "$_werr" >&2
            exit "$_rc"
        fi
        [ -z "$_werr" ] || echo "$_werr" >&2
        echo "HTTPS downloader (curl/wget-ssl) unavailable" >&2
        exit 12
    fi
    [ -z "$_werr" ] || echo "$_werr" >&2
    exit "$_rc"
}`
