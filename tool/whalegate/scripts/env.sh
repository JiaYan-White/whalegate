# Optional developer convenience for Git Bash / WSL.
#
#   source scripts/env.sh
#
# Most users do not need this file: a normal Go installation on PATH is enough.
# It exists for environments where `go` is not inherited from the shell profile,
# and for keeping the module/build caches inside the repository:
#
#   WHALEGATE_LOCAL_GOPATH=1 source scripts/env.sh
#
# Set WHALEGATE_CN_PROXY=1 to use goproxy.cn when no GOPROXY is configured.

_wg_self="${BASH_SOURCE[0]:-$0}"
_wg_scripts="$(cd "$(dirname "$_wg_self")" && pwd)"
_wg_root="$(cd "$_wg_scripts/../../.." && pwd)"

# Find a Go installation if it is not already on PATH. These are common install
# locations, not requirements; add your own to PATH instead of editing this list.
if ! command -v go >/dev/null 2>&1; then
	for _wg_dir in "$HOME/go/bin" /usr/local/go/bin /d/go_/bin /mnt/d/go_/bin; do
		if [ -x "$_wg_dir/go" ] || [ -x "$_wg_dir/go.exe" ]; then
			export PATH="$_wg_dir:$PATH"
			break
		fi
	done
fi

if ! command -v go >/dev/null 2>&1; then
	echo "whalegate: go was not found; install Go and put it on PATH" >&2
	unset _wg_self _wg_scripts _wg_root _wg_dir
	return 1 2>/dev/null || exit 1
fi

if [ "${WHALEGATE_LOCAL_GOPATH:-0}" = "1" ]; then
	_wg_path() {
		if command -v cygpath >/dev/null 2>&1; then
			cygpath -w "$1"
		elif command -v wslpath >/dev/null 2>&1; then
			wslpath -w "$1"
		else
			printf %s\n "$1"
		fi
	}
	export GOPATH="$(_wg_path "$_wg_root/tool/.gopath")"
	export GOMODCACHE="$(_wg_path "$_wg_root/tool/.gopath/pkg/mod")"
	export GOCACHE="$(_wg_path "$_wg_root/tool/.gopath/cache")"
	unset -f _wg_path
fi

if [ -z "${GOPROXY:-}" ] && [ "${WHALEGATE_CN_PROXY:-0}" = "1" ]; then
	export GOPROXY=https://goproxy.cn,direct
fi

: "${CGO_ENABLED:=0}"
export CGO_ENABLED

unset _wg_self _wg_scripts _wg_root _wg_dir
