#!/usr/bin/env python3
"""Disposable helper exercise. Run via credential_helper.sh, never with a real account."""
import hashlib
import json
import os
from pathlib import Path
import subprocess
import sys

VERSION = "beads.credential/v1"


def reply(kind, **fields):
    print(json.dumps(dict(apiVersion=VERSION, kind=kind, **fields)))
    sys.exit(int(kind == "CredentialError"))


def helper(action):
    req = json.loads(os.environ["BEADS_CREDENTIAL_REQUEST"])
    assert req["apiVersion"] == VERSION and req["kind"] == "CredentialRequest"
    assert req["action"] == action and req["interactive"] == (action == "login")
    assert "BD_TOKEN_CANARY" not in os.environ
    cfg = req["config"]
    root = Path(cfg["state"])
    account = cfg["account"]
    resource = req["resource"]
    assert resource in (req["origin"], req["origin"] + "/v-bdp")
    session = root / (account + hashlib.sha256(resource.encode()).hexdigest())
    if action != "get" and account == "reader":
        reply("CredentialError", error="unsupported_action")
    if action == "login":
        session.touch(mode=0o600)
        reply("Status")
    if action == "logout":
        session.unlink()
        reply("Status")
    if account != "reader" and not session.exists():
        reply("CredentialError", error="interaction_required")
    token = (root / "blue.token").read_text().strip()
    if account == "bad":
        token = "rejected"
        if req["refresh"]:
            assert req["refused_token_sha256"] == hashlib.sha256(token.encode()).hexdigest()
            (root / "refreshed").touch()
    reply("Credential", access_token=token, subject=account, provider={"id":"com.gascity.gasworks","name":"Gasworks SSO"})


def exercise(binary, url):
    root = Path.cwd()
    config = Path(os.environ["XDG_CONFIG_HOME"]) / "bd"
    config.mkdir(parents=True, exist_ok=True, mode=0o700)
    endpoints = [url, url + "/v-bdp"]
    catalog = [dict(id=name, resources=endpoints, helper=str(Path(__file__).resolve()),
                    config=dict(account=name, state=str(root)))
               for name in ("writer", "reader", "bad")]
    (config / "authn.json").write_text(json.dumps(catalog))
    secret = (root / "blue.token").read_text().strip()

    def bd(*args, ok=True, human=False, unsupported=False):
        run = subprocess.run([binary, *args] + ([] if human else ["--json"]), capture_output=True, text=True,
                             timeout=45, env=dict(os.environ, BD_TOKEN_CANARY="test"))
        assert secret not in run.stdout + run.stderr
        assert (run.returncode == 0) == ok, (args, run.returncode, run.stderr[:200])
        if ok:
            if human:
                return run.stdout
            assert ("local binding only" in run.stderr) == unsupported
            result = json.loads(run.stdout)
            return result[0] if isinstance(result, list) else result

    def identity(name, account):
        row = bd("remote", "whoami", name)
        assert row["name"] == name and row["state"] == "unknown"
        assert row["helperSubject"] == account and row["loginState"] == "signedIn"
        text = bd("remote", "whoami", name, human=True)
        assert "helper-reported" in text and "Gasworks SSO" in text and account in text

    for proto, endpoint in zip(("v0", "bdp"), endpoints):
        for account in ("writer", "reader"):
            name = proto + account
            bd("remote", "add", name, endpoint, "--protocol", proto)
            row = bd("remote", "login", name, "--provider", account, unsupported=account == "reader")
            assert row["name"] == name and row["provider"] == account
            assert row["providerName"] == "Gasworks SSO"
            assert bd("remote", "show", name)["providerInfo"]["id"] == "com.gascity.gasworks"
            identity(name, account)
            issue = bd("-R", name, "create", name, "--type", "task")
            assert bd("-R", name, "show", issue["id"])["title"] == name
            bd("remote", "login", name, "--provider", "bad", ok=False)
            assert (root / "refreshed").exists()
            (root / "refreshed").unlink()
            identity(name, account)
            assert bd("-R", name, "show", issue["id"])["title"] == name
            print("PASS", name, "login, write, read, rejected replacement, readback")
    for proto in ("v0", "bdp"):
        identity(proto+"writer", "writer")
        assert bd("remote", "logout", proto+"writer")["removed"]
        bd("-R", proto+"writer", "list", ok=False)
        identity(proto+"reader", "reader")
        assert bd("remote", "logout", proto+"reader", unsupported=True)["removed"]
        print("PASS", proto, "isolated logout")


if __name__ == "__main__":
    if len(sys.argv) == 2:
        helper(sys.argv[1])
    else:
        exercise(*sys.argv[1:])
