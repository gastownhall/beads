# seen-server.sh: what the job server is running, from its own process list (owner 8 Dec). Output per kind:
#   SEEN|kind|processes|oldest minutes|cpu cores in use now (one 1 s top frame)
top -b -n2 -d1 -c -w 512 | awk '/^top -/{f++} f==2 && $1 ~ /^[0-9]+$/ {print $1, $9}' > /tmp/seen-cpu.$$
ps -eo pid=,etimes=,comm=,args= | awk -v cf=/tmp/seen-cpu.$$ 'BEGIN{while((getline l < cf)>0){split(l,x," "); cpu[x[1]]=x[2]}}
  {p=$1; e=$2; c=$3; $1=$2=$3=""; a=$0; k=""
  if (a ~ /prove-ref/) k="proof runner"; else if (c ~ /grok/) k="Grok agent"; else if (a ~ /codex/) k="Codex agent"
  else if (c ~ /claude/) k="Claude agent"; else if (c ~ /^node|^MainThr/) k="test processes"
  if (k != "") { n[k]++; if (e > o[k]) o[k] = e; u[k] += cpu[p] } }
  END { for (k in n) printf "SEEN|%s|%d|%d|%.1f\n", k, n[k], o[k]/60, u[k]/100 }'
rm -f /tmp/seen-cpu.$$
