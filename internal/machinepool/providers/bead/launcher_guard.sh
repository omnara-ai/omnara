process_start_time() {
    case "$1" in ''|*[!0-9]*) return 1 ;; esac
    IFS= read -r stat <"/proc/$1/stat" || return 1
    # The command name is parenthesized and can contain spaces and parentheses.
    set -- ${stat##*) }
    case "$1" in X|x|Z) return 1 ;; esac
    printf '%s' "${20:?}"
}

lock=$1
confirmation=$2
shift 2
IFS= read -r boot_id </proc/sys/kernel/random/boot_id || exit 1
start=$(process_start_time "$$") || exit 1
slot=0
# Keep stale slots so competing launchers never replace a lock that changed
# between checking it and claiming it.
while ! ln -sT "$$:$start:$boot_id" "$lock.$slot" 2>/dev/null; do
    holder=$(readlink "$lock.$slot") || exit 1
    pid=${holder%%:*}
    if birth=$(process_start_time "$pid" 2>/dev/null) && [ "$holder" = "$pid:$birth:$boot_id" ]; then
        printf '%s' "$confirmation"
        exit 0
    fi
    slot=$((slot + 1))
done
printf '%s' "$confirmation"
exec "$@"
