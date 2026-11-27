"""Run experiment specs on a Colab CPU runtime (no interference from a desktop).

Upload the bundle made from cross-compiled binaries, specs and length data to /content/colab.tgz, then
colab exec -s NAME -f scripts/colab_run.py. The gateway gets 4 vCPUs on two
physical cores (both hyper-threads of cores 0 and 1 on an 8-vCPU runtime; check the printed topology),
the mock and the load generator get the other two cores. GATEWAY_CPUS / OTHER_CPUS override. Runs in the background; poll /content/run.log.
"""
import os
import pathlib
import subprocess

specs = os.environ.get("SPECS", "smoke").split(",")
gw = os.environ.get("GATEWAY_CPUS", "0,1,4,5")
# GOMEMLIMIT for the gateway, to run it as on a 4 GB machine (the runtime collects harder near the limit).
gwenv = f"env GOMEMLIMIT={os.environ['GATEWAY_MEMLIMIT']} " if os.environ.get("GATEWAY_MEMLIMIT") else ""
other = os.environ.get("OTHER_CPUS", "2,3,6,7")
print(subprocess.run("nproc; free -g | head -2; lscpu | grep -E 'Model name|Thread|Core'; lscpu -e=CPU,CORE; "
                     "ulimit -Hn; cat /proc/sys/net/core/somaxconn; cat /proc/sys/net/ipv4/ip_local_port_range; uptime",
                     shell=True, capture_output=True, text=True).stdout)
pathlib.Path("/content/lgw").mkdir(exist_ok=True)
subprocess.run(["tar", "xzf", "/content/colab.tgz", "-C", "/content/lgw"], check=True)
# The hard limit may be lower than wanted; raise as far as allowed.
lines = ["cd /content/lgw", "ulimit -n $(ulimit -Hn)", "export TRACER_COMMIT=$(cat commit.txt)",
         "sysctl -w net.core.somaxconn=4096 net.ipv4.ip_local_port_range='20000 65000' || true"]
for s in specs:
    lines.append(f"taskset -c {other} ./experiment -spec experiments/{s}.json -data datasets -out results/{s} "
                 f"-gateway ./gateway -mock ./mockllm -gateway-prefix '{gwenv}taskset -c {gw}' || echo {s} FAILED")
lines.append("echo ALL-DONE")
pathlib.Path("/content/lgw/run.sh").write_text("\n".join(lines) + "\n")
subprocess.Popen(["setsid", "bash", "/content/lgw/run.sh"], stdout=open("/content/run.log", "w"),
                 stderr=subprocess.STDOUT, stdin=subprocess.DEVNULL)
print("started", specs)
