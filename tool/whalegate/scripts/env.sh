# whalegate dev environment - source this before any go command.
#   source scripts/env.sh
#
# Why this file exists:
#   1. Go lives in D:\go_\bin but this shell may not inherit it from PATH.
#   2. The default GOPATH is not writable in every sandbox/profile.
#   3. GOPATH/GOMODCACHE/GOCACHE must be Windows-style absolute paths when
#      the Go toolchain is a Windows binary (Git Bash and WSL interop).
#   4. Paths are derived from this file, so moving the project does not
#      strand the module cache on the old drive path.

_wg_self="${BASH_SOURCE[0]:-$0}"
_wg_scripts="$(cd "$(dirname "$_wg_self")" && pwd)"
_wg_root="$(cd "$_wg_scripts/../../.." && pwd)"

_wg_win() {
	if command -v cygpath >/dev/null 2>&1; then
		cygpath -w "$1"
	elif command -v wslpath >/dev/null 2>&1; then
		wslpath -w "$1"
	else
		printf %s\n "$1"
	fi
}

_wg_go_bin=""
for _wg_dir in /d/go_/bin /mnt/d/go_/bin; do
	if [ -x "$_wg_dir/go.exe" ]; then
		_wg_go_bin="$_wg_dir"
		break
	fi
done

if [ -n "$_wg_go_bin" ]; then
	export PATH="$_wg_go_bin:$PATH"
	# WSL bash does not resolve bare "go" to go.exe the way Git Bash does.
	# Define wrappers for this session so go, gofmt and make recipes all work.
	_wg_go_exe="$_wg_go_bin/go.exe"
	_wg_gofmt_exe="$_wg_go_bin/gofmt.exe"
	go() { "$_wg_go_exe" "$@"; }
	gofmt() { "$_wg_gofmt_exe" "$@"; }
	export -f go gofmt
fi

export GOPROXY=https://goproxy.cn,direct
export GOPATH="$(_wg_win "$_wg_root/tool/.gopath")"
export GOMODCACHE="$GOPATH\pkg\mod"
export GOCACHE="$GOPATH\cache"
export CGO_ENABLED=0

unset _wg_self _wg_scripts _wg_root _wg_dir _wg_go_bin
