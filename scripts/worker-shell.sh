# Sourced by every bash a Samrajya session starts (mahamantri sets BASH_ENV
# to it): kill, pkill and killall refuse to touch what keeps Samrajya
# running - the user's service manager and PID 1 above it, mahamantri, and
# the sessions with their plugin. Anything else is killed as ever.
#
# Why: a cleanup that killed "the parent" of a leftover job killed the user's
# service manager, and with it Samrajya and every session.
#
# It guards against mistakes, not malice: sh -c 'kill ...', /bin/kill and
# other languages' kill go around it. scripts/samrajya-guard brings back what
# is killed anyway.
#
# No name here starts with "_": Claude Code hands its tool's shells the
# functions through a snapshot, which leaves such names out.

# samrajya_is PID: prints what PID is to Samrajya, if anything.
samrajya_is() {
  local pid=$1 cg="" args=() name
  [[ $pid == 1 ]] && { echo "PID 1, the system itself"; return; }
  { read -r cg </proc/"$pid"/cgroup; } 2>/dev/null || return 1
  case $cg in
    */user@*.service/init.scope) echo "the user's service manager (systemd --user)"; return ;;
    */"${SAMRAJYA_SERVICE:-samrajya-mahamantri}"*.service*) echo "mahamantri, Samrajya's service"; return ;;
  esac
  { mapfile -d '' -t args </proc/"$pid"/cmdline; } 2>/dev/null || return 1
  name=${args[0]:-}
  case "${name##*/} ${args[1]:-}" in
    "claude daemon" | "claude bg-pty-host" | "claude bg-spare") echo "a Claude Code session or its daemon"; return ;;
    *" "*/claude-channel/plugin/server.mjs) echo "a session's Samrajya plugin"; return ;;
  esac
  return 1
}

# samrajya_spares COMMAND TARGET...: whether COMMAND may go ahead. It may
# not if a target (a PID, or -PGID for a process group) is Samrajya's.
samrajya_spares() {
  local cmd=$1 t pid what
  shift
  for t in "$@"; do
    what="" pid=$t
    case $t in
      -1) what="every process of this user" ;;
      -[0-9]*) for pid in $(command pgrep -g "${t#-}"); do what=$(samrajya_is "$pid") && break; done ;;
      "" | 0 | *[!0-9]*) ;; # this shell's own group, a job (%1), not a PID
      *) what=$(samrajya_is "$t") ;;
    esac
    [[ -n $what ]] || continue
    echo "$cmd: refused, nothing was killed: $pid is $what, and Samrajya stops without it. Kill only PIDs you started and wrote down, never a parent looked up with ps." >&2
    return 1
  done
}

samrajya_may_kill() {
  case ${1:-} in
    -l | -L | -0) return 0 ;; # lists signals; only asks whether it runs
    -s | -n) [[ ${2:-} == 0 ]] && return 0; shift; shift ;;
    -- | [!-]* | "") ;;
    *) shift ;; # the signal: -9, -TERM
  esac
  [[ ${1:-} == -- ]] && shift
  samrajya_spares kill "$@"
}

samrajya_may_pkill() {
  # pgrep takes pkill's arguments but for the signal and --echo.
  local a args=() skip=""
  for a in "$@"; do
    [[ -n $skip ]] && { skip=""; continue; }
    case $a in
      -0) return 0 ;;
      --signal) skip=1 ;;
      --signal=* | -e | --echo | -[0-9]* | -[[:upper:]][[:upper:]]*) ;;
      *) args+=("$a") ;;
    esac
  done
  samrajya_spares pkill $(command pgrep "${args[@]}" 2>/dev/null)
}

samrajya_may_killall() {
  local a pids=()
  for a in "$@"; do [[ $a == -* ]] || pids+=($(command pgrep -x -- "$a" 2>/dev/null)); done
  samrajya_spares killall "${pids[@]}"
}

kill() { samrajya_may_kill "$@" && builtin kill "$@"; }
pkill() { samrajya_may_pkill "$@" && command pkill "$@"; }
killall() { samrajya_may_killall "$@" && command killall "$@"; }

# samrajya_word VALUED ARG...: sets samrajya_at to where the command that
# xargs or sudo runs is among their arguments: the first that is not an
# option, an assignment or the value of an option in VALUED.
samrajya_word() {
  local valued=" $1 " a
  shift
  samrajya_at=0
  while (($#)); do
    a=$1
    case $valued in *" $a "*) shift; samrajya_at=$((samrajya_at + 1)) ;; *) [[ $a == -* || $a == *=* ]] || return 0 ;; esac
    (($#)) && shift
    samrajya_at=$((samrajya_at + 1))
  done
}

# "... | xargs kill" runs the kill program, not the function: give it a bash.
xargs() {
  local a=("$@") samrajya_at
  samrajya_word "-a -d -E -I -L -n -P -s" "$@"
  case ${a[samrajya_at]:-} in
    kill | pkill | killall) a=("${a[@]:0:samrajya_at}" bash -c "${a[samrajya_at]}"' "$@"' "${a[@]:samrajya_at}") ;;
  esac
  command xargs "${a[@]}"
}

sudo() {
  local a=("$@") samrajya_at
  samrajya_word "-C -D -g -h -p -R -r -T -t -U -u" "$@"
  case ${a[samrajya_at]:-} in
    kill | pkill | killall) "samrajya_may_${a[samrajya_at]}" "${a[@]:samrajya_at+1}" || return 1 ;;
  esac
  command sudo "$@"
}
