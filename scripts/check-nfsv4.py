"""Exercise the shipped executable, including its private Core IPC path."""
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile

env = os.environ
stage = Path(sys.argv[1])
provider = stage / "provider"
password = Path(env["IR_NFS_PASSWORD_FILE"]).read_text().rstrip("\n")
failures = []


def check(version, mode, export, allow=True, wrong=False, server=None):
    name = f"NFS {version} {mode} {export}"
    if wrong:
        name += " invalid password"
    if server:
        name += " missing service principal"
    values = dict(version=version, security=mode, export=export, server=server or env["IR_NFS_SERVER"])
    config = {"values": values}
    if mode != "sys":
        values.update(username=env["IR_NFS_PRINCIPAL"], kdc=env["IR_NFS_KDC"])
        config["secrets"] = {"password": password + ("!" if wrong else "")}
    raw = json.dumps(config).encode()
    print("Checking", name, flush=True)
    result = subprocess.run([provider, "--capacity"], input=raw, capture_output=True, timeout=45)
    if password.encode() in result.stdout + result.stderr:
        raise RuntimeError("private input in provider output")
    if not allow:
        if result.returncode != 1 or result.stdout or result.stderr:
            failures.append((name, "expected a clean authentication/authorization failure"))
        else:
            print("Rejected as required", flush=True)
        return
    if result.returncode:
        failures.append((name, "capacity status", result.returncode))
        return
    info = json.loads(result.stdout)
    if not (info["blocks"] > 0 and info["block_size"] == 1 and
            0 <= info["available"] <= info["free"] <= info["blocks"]):
        failures.append((name, "capacity counters"))
        return
    with tempfile.NamedTemporaryFile(dir=env["HOME"]) as cfg:
        cfg.write(raw)
        cfg.flush()
        result = subprocess.run([stage / "conformance", "--binary", provider, "--config", cfg.name,
                                 "--json"], capture_output=True, timeout=135)
    if password.encode() in result.stdout + result.stderr:
        raise RuntimeError("private input in conformance output")
    report = json.loads(result.stdout)
    if result.returncode or not report.get("passed"):
        failures.append((name, "protocol", [c["name"] for c in report["checks"] if not c["pass"]]))
    else:
        print("Capacity and Core protocol checks passed:", len(report["checks"]), flush=True)


for minor in ("4.0", "4.1", "4.2"):
    for flavor in ("sys", "krb5", "krb5i", "krb5p"):
        check(minor, flavor, env["IR_NFS_EXPORT"])
for flavor in ("sys", "krb5", "krb5i", "krb5p"):
    check("4.1", flavor, env["IR_NFS_STRICT_EXPORT"], allow=flavor == "krb5p")
check("4.1", "krb5p", env["IR_NFS_EXPORT"], False, wrong=True)
check("4.1", "krb5p", env["IR_NFS_EXPORT"], False, server=env["IR_NFS_KDC"])
if failures:
    for failure in failures:
        print("FAIL", *failure)
    sys.exit(1)
print("All 18 NFSv4, Kerberos, privacy-only and isolation checks passed")
