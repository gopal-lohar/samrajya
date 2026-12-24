#!/bin/bash
# Tests worker-shell.sh. Signals go only to processes started here, among
# them look-alikes of a session and of its plugin; for anything real, and for
# "kill everything", only the decision is asked (samrajya_may_*, which
# cannot signal). So it is safe on a machine where Samrajya runs.
here=$(cd "$(dirname "$0")" && pwd)
tmp=$(mktemp -d)
export BASH_ENV=$here/worker-shell.sh
fails=0
ok() { # NAME GOT WANT
  if [[ $2 == "$3" ]]; then echo "ok    $1"; else echo "FAIL  $1: got [$2], want [$3]"; fails=$((fails + 1)); fi
}
alive() { [[ -e /proc/$1 && $(cut -d' ' -f3 "/proc/$1/stat" 2>/dev/null) != Z ]]; }
# try NAME WANT PID COMMAND: runs COMMAND in a new bash, as a session's tool
# does, and says whether PID was killed or refused.
try() {
  local name=$1 want=$2 pid=$3 out got=neither
  out=$(P=$pid O=$own timeout 20 bash -c "$4" 2>&1)
  for _ in 1 2 3 4 5 6 7 8 9 10; do alive "$pid" || break; [[ $out == *refused* ]] && break; sleep 0.1; done
  if ! alive "$pid"; then got=killed; elif [[ $out == *"refused, nothing was killed"* ]]; then got=refused; fi
  ok "$name" "$got" "$want"
}

mkdir -p "$tmp/claude-channel/plugin" "$tmp/bin"
printf 'while :; do read -rt 1 <> <(:); done\n' | tee "$tmp/bg-spare" "$tmp/daemon" "$tmp/claude-channel/plugin/server.mjs" >"$tmp/job"
printf '#!/bin/bash\n[[ $1 == -n ]] && shift\nexec env -u BASH_ENV "$@"\n' >"$tmp/bin/sudo"
chmod +x "$tmp/bin/sudo"
export PATH="$tmp/bin:$PATH"
started=()
start() { (cd "$tmp" && exec setsid "$@") >/dev/null 2>&1 & started+=($!); disown; pid=$!; sleep 0.2; }
start bash -c 'exec -a claude bash bg-spare'; session=$pid
start bash -c 'exec -a claude bash daemon'; daemon=$pid
start bash "$tmp/claude-channel/plugin/server.mjs"; plugin=$pid
new_own() { start bash "$tmp/job"; own=$pid; }
new_own
trap 'builtin kill -9 "${started[@]}" 2>/dev/null; rm -rf "$tmp"' EXIT
for p in "$session" "$daemon" "$plugin" "$own"; do alive "$p" || { echo "FAIL  could not start the look-alikes"; exit 1; }; done

try "a session" refused "$session" 'kill $P'
try "a session, -9" refused "$session" 'kill -9 $P'
try "a session, -s KILL" refused "$session" 'kill -s KILL $P'
try "a session's process group" refused "$session" 'kill -TERM -- -$P'
try "a session's process group, no --" refused "$session" 'kill -9 -$P'
try "the sessions' daemon" refused "$daemon" 'kill $P'
try "a session's plugin" refused "$plugin" 'kill $P'
try "from a script a session runs" refused "$session" 'echo "kill \$1" > '"$tmp"'/s.sh; bash '"$tmp"'/s.sh $P'
try "xargs kill" refused "$session" 'echo $P | xargs kill'
try "xargs -r -n 1 kill -9" refused "$session" 'echo $P | xargs -r -n 1 kill -9'
try "xargs -I{} kill {}" refused "$session" 'echo $P | xargs -I{} kill {}'
try "sudo kill" refused "$session" 'sudo kill -9 $P'
try "sudo -n kill" refused "$session" 'sudo -n kill $P'
try "pkill -f" refused "$plugin" "pkill -f $tmp/claude-channel/plugin"
try "pkill -9 -f" refused "$plugin" "pkill -9 -f $tmp/claude-channel/plugin"
try "sudo pkill -f" refused "$plugin" "sudo pkill -f $tmp/claude-channel/plugin"
# The cleanup that took everything down: a parent, and the job itself.
try "a parent and the job: the parent" refused "$session" 'kill $P $O'
ok "a parent and the job: the job is left too" "$(alive "$own" && echo alive)" alive

try "a process of its own" killed "$own" 'kill $P'; new_own
try "its own, -9" killed "$own" 'kill -9 $P'; new_own
try "its own process group" killed "$own" 'kill -- -$P'; new_own
try "its own, xargs" killed "$own" 'echo $P | xargs -r kill -9'; new_own
try "its own, sudo" killed "$own" 'sudo -n kill $P'; new_own
try "its own, pkill -f" killed "$own" "pkill -f $tmp/job"; new_own
try "its own, under set -eu" killed "$own" 'set -eu; kill -TERM "$P"; echo on'

run() { P=$session bash -c "$1" 2>&1; }
ok "kill -0 still asks whether it runs" "$(run 'kill -0 $P && echo runs')" runs
ok "kill -l still lists signals" "$(run 'kill -l 9')" KILL
ok "a job of the shell" "$(run 'sleep 30 & kill %1 && echo killed')" killed
echo kill >"$tmp/word"
ok "xargs of something else" "$(run "echo $tmp/word | xargs grep -c kill; echo a b | xargs -n 1 echo kill")" $'1\nkill a\nkill b'
ok "sudo of something else" "$(run 'sudo echo kill 1')" "kill 1"
ok "a script under set -eu goes on" "$(run 'set -eu; kill $P 2>/dev/null || echo refused; echo on')" $'refused\non'

decide() { bash -c "$1 2>&1 >/dev/null | grep -o 'refused' || echo allowed"; }
ok "kill -9 -1" "$(decide 'samrajya_may_kill -9 -1')" refused
ok "PID 1" "$(decide 'samrajya_may_kill 1')" refused
ok "sudo's PID 1" "$(decide 'samrajya_may_kill -9 1')" refused
manager=$(systemctl show -p MainPID --value "user@$UID.service" 2>/dev/null)
if [[ ${manager:-0} != 0 ]]; then
  ok "this user's service manager" "$(decide "samrajya_may_kill $manager")" refused
else
  echo "skip  this user's service manager: none runs here"
fi

echo
((fails == 0)) && echo "all passed" || { echo "$fails failed"; exit 1; }
