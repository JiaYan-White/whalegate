# whalegate dev environment — source this before any go command.
#   source scripts/env.sh
#
# Why this file exists:
#   1. `go` lives in D:\go_\bin but this shell does not inherit it from PATH.
#   2. The default GOPATH C:\Users\白\go is not writable in this sandbox
#      ("go: could not create module cache ... Access is denied").
#   3. GOPATH/GOMODCACHE/GOCACHE must be Windows-style absolute paths.
#      MSYS-style /d/... makes go fail with "GOPATH entry is relative".
#   4. Every path below is derived from this file's own location, so moving the
#      project directory does not strand the module cache on the old drive path.
#      (It used to hardcode D:\beq\document\tool\.gopath, which broke the build
#      the moment the tree moved to D:\beq\document\whalegate.)

# .../whalegate/scripts -> .../whalegate/scripts
_wg_scripts="$(cd "$(dirname "${BASH_SOURCE[0]:-$0}")" && pwd)"
# .../whalegate/scripts -> the project root that holds tool/ (three levels up)
_wg_root="$(cd "$_wg_scripts/../../.." && pwd)"

# Go and the sandboxed caches need native Windows paths.
_wg_win() {
	if command -v cygpath >/dev/null 2>&1; then
		cygpath -w "$1"
	else
		printf '%s\n' "$1"
	fi
}

export PATH="/d/go_/bin:$PATH"
export GOPROXY=https://goproxy.cn,direct
export GOPATH="$(_wg_win "$_wg_root/tool/.gopath")"
export GOMODCACHE="$GOPATH\\pkg\\mod"
export GOCACHE="$GOPATH\\cache"
export CGO_ENABLED=0

unset _wg_scripts _wg_root
