# paths.sh: source me. Loads the project settings (config/project.env) and this machine's settings
# (config/machines/<machine>.env); see config/README.md. Values already in the environment win.
# On a worker machine a single paths.env beside this file is used instead (put there by scripts/install.sh).
_ap_dir=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
export BL_ROOT=${BL_ROOT:-$(dirname "$_ap_dir")}
export BL_CONFIG=${BL_CONFIG:-$BL_ROOT/config}
_ap_file=
if [ -f "$_ap_dir/paths.env" ]; then _ap_file=$_ap_dir/paths.env
elif [ -n "${BL_PATHS_MACHINE:-}" ]; then _ap_file=$BL_CONFIG/machines/$BL_PATHS_MACHINE.env
else _ap_h=$(hostname); for f in "$BL_CONFIG"/machines/*.env; do
    grep -qiE "^HOSTNAMES=(.*,)?$_ap_h(,.*)?\$" "$f" 2>/dev/null && { _ap_file=$f; break; }; done
  [ -n "$_ap_file" ] || _ap_file=$BL_CONFIG/machines/this-pc.env; fi
[ -f "$_ap_file" ] || { echo "paths.sh: no settings file $_ap_file (copy config/machines/*.env.example)" >&2; return 2 2>/dev/null || exit 2; }
_ap_load() {
  while IFS='=' read -r _k _v; do
    case $_k in ''|\#*|HOSTNAMES) continue;; esac
    _v=${_v%$'\r'}; _v=${_v//\$HOME/$HOME}; _v=${_v/#\~/$HOME}
    [ -n "$_v" ] || continue   # an empty setting is left unset, so a program's own default still applies
    [ -n "${!_k:-}" ] || export "$_k=$_v"
  done < "$1"; }
_ap_load "$_ap_file"
[ -f "$BL_CONFIG/project.env" ] && _ap_load "$BL_CONFIG/project.env"
export BL_PATHS_FILE=$_ap_file
export BL_REGISTER=${BL_REGISTER:-$BL_HOME/ACTION-REGISTER.md}
export BL_ACTION_PREFIX=${BL_ACTION_PREFIX:-A}
# the second PC's name in the data files (jobs.tsv, running.tsv, usage.csv, branch refs); its settings file stays machines/pc2.env
export BL_PC2_NAME=${BL_PC2_NAME:-pc2}
# the tracker wrapper every script calls (default: this repository's bin/bd.sh)
export BL_BD=${BL_BD:-$BL_ROOT/bin/bd.sh}
# bl_remote MACHINE NAME: a value from another machine's file (for commands sent there)
bl_remote() { sed -n "s/^$2=//p" "$BL_CONFIG/machines/$1.env" 2>/dev/null | tr -d '\r' | head -1; }
