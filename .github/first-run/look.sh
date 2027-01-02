crewship_since=''; crewship_execs=1
crewship_left=NOTHING
for crewship_tool in id tr grep cat awk; do command -v "$crewship_tool" >/dev/null 2>&1 || crewship_left=UNKNOWN; done
case "$crewship_since" in *[!0-9]*) crewship_since='';; esac
crewship_works() {
 case "$crewship_mark" in
 -) [ "${crewship_p##*:}" = pane ] && grep -qsx "${crewship_id%%:*} ${crewship_id#*:}" /crew/runs/*/*/.crewship-tmux-pane
  return;;
 =/*) crewship_q=''; [ -r "${crewship_mark#=}/pid" ] || return 1
  read -r crewship_q < "${crewship_mark#=}/pid" || : # written without a line end
  case "$crewship_q" in ''|*[!0-9]*) return 1;; esac
  [ -d "/proc/$crewship_q" ]; return;;
 ?*/?*) for crewship_file in "/tmp/crewship-direct-${crewship_mark#*/}.pid" "/crew/runs/$crewship_mark/.crewship-tmux-pane"; do
   crewship_q=''; [ -r "$crewship_file" ] && read -r crewship_q crewship_stamp < "$crewship_file" || continue
   case "$crewship_q" in ''|*[!0-9]*) continue;; esac
   [ "$(awk '{ sub(/^.*\) /, ""); print ($1 == "Z" ? "" : $20) }' "/proc/$crewship_q/stat" 2>/dev/null)" != "$crewship_stamp" ] || return 0
  done;;
 esac
 return 1
}
crewship_seen=''; crewship_busy=''; crewship_gone=''
crewship_stat() { crewship_got=''
 while IFS= read -r crewship_line || [ -n "$crewship_line" ]; do crewship_got=1; printf '%s\n' "$crewship_line"; done < "/proc/$1/stat"
 [ -n "$crewship_got" ] || [ ! -d "/proc/$1" ] || echo CUT
}
crewship_table() {
 crewship_last=''; read -r crewship_q crewship_q crewship_q crewship_q crewship_last < "/proc/loadavg" || :
 case "$crewship_last" in ''|*[!0-9]*) ;; *)
  cat /proc/[0-9]*/stat || for crewship_each in /proc/[0-9]*; do crewship_stat "${crewship_each##*/}"; done
  crewship_n=0
  while crewship_next=''; read -r crewship_q crewship_q crewship_q crewship_q crewship_next < "/proc/loadavg"; do
   case "$crewship_next" in "$crewship_last") return 0;; ''|*[!0-9]*) break;; esac
   [ "$crewship_next" -gt "$crewship_last" ] && [ $((crewship_n+crewship_next-crewship_last)) -lt 4000 ] || break
   crewship_n=$((crewship_n+crewship_next-crewship_last))
   while [ "$crewship_last" -lt "$crewship_next" ]; do
    crewship_last=$((crewship_last+1))
    crewship_stat "$crewship_last"
   done
  done;;
 esac
 for crewship_n in 1 2 3; do
  set -- /proc/[0-9]*/stat
  crewship_q="$*"; cat "$@" || for crewship_each in /proc/[0-9]*; do crewship_stat "${crewship_each##*/}"; done; set -- /proc/[0-9]*/stat
  [ "$crewship_q" != "$*" ] || return 0
 done
 echo CUT
}
if [ "$crewship_left" = NOTHING ]; then crewship_uid=$(id -u) || crewship_left=UNKNOWN
for crewship_round in 1 2 3 4 5 6; do
 [ "$crewship_round" -le 3 ] || [ -n "$crewship_gone" ] || break
 crewship_gone=''
 crewship_young=$(crewship_table 2>/dev/null | awk -v self="$$" -v real=1 -v since="$crewship_since" -v execs="$crewship_execs" '$0 == "CUT" { print; next }
{ s = $0; pid = s; sub(/ .*/, "", pid); r = s
 if (s !~ /^[0-9]+ \(/ || !sub(/^.*\) /, "", r) || split(r, f, " ") < 20) { broken = 1; next }
 name[pid] = substr(s, length(pid) + 3, length(s) - length(pid) - length(r) - 4)
 state[pid] = f[1]; parent[pid] = f[2]; sess[pid] = f[4]; start[pid] = f[20] }
END { if (broken || (real && (!(self in start) || !(1 in start)))) { print "UNREADABLE"; exit }
 if (since == "") since = (1 in start) ? start[1] + 200 : 0
 for (p in start) { if (p == 1 || p == self || state[p] ~ /^[ZX]/ || ((self in start) && sess[self] > 0 && sess[p] == sess[self])) continue
  ours = 0
  for (q = p; q != 1 && (parent[q] in start) && ++deep[p] < 1000; ) { q = parent[q]; if (q == self) ours = 1 }
  if (ours) continue
  kind = (q != 1 && parent[q] == 0) ? "exec" : "free"
  if (start[p] + 0 < since + 0 && !(execs && kind == "exec")) continue
  if (name[parent[p]] == "tmux: server") kind = "pane"
  if (name[p] == "tmux: server") kind = "server"
  print p ":" start[p] ":" kind } }') || crewship_left=UNKNOWN
 crewship_new=''
 for crewship_p in $crewship_young; do case "$crewship_p" in
  UNREADABLE) crewship_left=UNKNOWN;;
  CUT) crewship_gone=1;;
  *:server) ;;
  *) case " $crewship_seen " in *" $crewship_p "*) ;; *) crewship_new="$crewship_new $crewship_p";; esac;;
 esac; done
 [ -n "$crewship_new" ] || continue
 crewship_seen="$crewship_seen$crewship_new"
 crewship_told=$(for crewship_e in $crewship_new; do printf '\000=%s\000' "$crewship_e"; cat "/proc/${crewship_e%%:*}/environ" 2>/dev/null || printf '!\000'; done | tr '\n\000' '\r\n' | awk -v want="$crewship_new " -v left='RUNMARK' -v runs='/crew/runs/' -v script='CREWSHIP_SCRIPT_CONTROL=' 'function done() { if (p != "") print p "," (a ? "LEFT" : m != "" ? m : b ? "none" : "-") }
substr($0, 1, 1) == "=" && index(want, " " substr($0, 2) " ") { done(); p = substr($0, 2); a = b = 0; m = ""; next }
END { done() }
$0 != "" { b = 1 }
index($0, left) { a = 1 }
index($0, "HOME=" runs) == 1 && m == "" { split(substr($0, length(runs) + 6), f, "/"); if (f[1] f[2] ~ /^[A-Za-z0-9_-]+$/ && f[1] != "" && f[2] != "") m = f[1] "/" f[2] }
index($0, script) == 1 { v = substr($0, length(script) + 1); if (v ~ /^\/[^ \t\r*?[]*$/) m = "=" v }')
 case "$crewship_told" in *"${crewship_new##* },"*) ;; *) crewship_left=UNKNOWN;; esac # cut short
 for crewship_p in $crewship_told; do
  crewship_mark=${crewship_p#*,}; crewship_p=${crewship_p%%,*}; crewship_id=${crewship_p%:*}
  case "$crewship_mark" in
  LEFT) crewship_left=LEFT; break 2;;
  -) crewship_works && continue;;
  */*) case " $crewship_busy " in *" $crewship_mark "*) continue;; esac
   if crewship_works; then crewship_busy="$crewship_busy $crewship_mark"; continue; fi;;
  esac
  [ "$crewship_left" = NOTHING ] && { [ -n "$crewship_execs" ] || [ "${crewship_p##*:}" != exec ]; } || continue
  crewship_dir="/proc/${crewship_p%%:*}"
  # Gone before anybody could judge it: a child it left is in the next table.
  # One that is there but cannot be read may be the one in question.
  crewship_who=$(grep '^Uid:' "$crewship_dir/status" 2>/dev/null)
  case "$crewship_who" in Uid:*) ;; *)
   if [ -d "$crewship_dir" ]; then crewship_left=UNKNOWN; else crewship_gone=1; fi
   continue;;
  esac
  for crewship_who in ${crewship_who#Uid:}; do break; done
  [ "$crewship_who" = "$crewship_uid" ] || continue
  if grep -q '^State:[[:space:]]*[ZX]' "$crewship_dir/status" 2>/dev/null; then crewship_gone=1; else crewship_left=UNKNOWN; fi
 done
done; fi
[ "$crewship_left" != NOTHING ] || [ -z "$crewship_gone" ] || crewship_left=UNKNOWN
echo "$crewship_left"