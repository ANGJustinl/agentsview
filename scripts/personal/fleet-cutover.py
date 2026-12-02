#!/usr/bin/env python3
"""Switch the Fleet Hub upstream with a verified route and reversible backup."""

import argparse
import fcntl
import json
import os
from pathlib import Path
import re
import subprocess
import tempfile
import time
import urllib.request


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args, **kwargs):
        return None


def get_json(url, token, host=None, timeout=4):
    headers = {"Authorization": "Bearer " + token, "Accept": "application/json"}
    if host:
        headers["Host"] = host
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}), NoRedirect())
    with opener.open(urllib.request.Request(url, headers=headers), timeout=timeout) as reply:
        return json.loads(reply.read(8 << 20))


def ping(port, token, host=None):
    value = get_json(f"http://127.0.0.1:{port}/api/ping", token, host)["instance_id"]
    if not isinstance(value, str) or not value:
        raise ValueError("Hub did not return an instance ID")
    return value


def wait_for_route(port, token, host, expected):
    deadline = time.monotonic() + 12
    consecutive = 0
    while time.monotonic() < deadline:
        try:
            if ping(port, token, host) == expected:
                consecutive += 1
                if consecutive == 3:
                    return
            else:
                consecutive = 0
        except (OSError, ValueError, KeyError):
            consecutive = 0
        time.sleep(0.25)
    raise RuntimeError("proxy did not reach the expected Hub")


def atomic_write(path, content, stat):
    descriptor, name = tempfile.mkstemp(prefix=".fleet-upstream-", dir=path.parent)
    try:
        with os.fdopen(descriptor, "wb") as output:
            os.fchown(output.fileno(), stat.st_uid, stat.st_gid)
            os.fchmod(output.fileno(), stat.st_mode & 0o777)
            output.write(content)
            output.flush()
            os.fsync(output.fileno())
        os.replace(name, path)
        directory = os.open(path.parent, os.O_RDONLY | os.O_DIRECTORY)
        try:
            os.fsync(directory)
        finally:
            os.close(directory)
    finally:
        Path(name).unlink(missing_ok=True)


def switch(args, token):
    config = args.include
    if config.is_symlink() or not config.is_file():
        raise ValueError("expected the regular nginx include that holds the Hub upstream")
    original = config.read_bytes()
    stat = config.stat()
    source = ping(args.from_port, token)
    target = ping(args.to_port, token)
    if source == target:
        raise ValueError("both ports lead to the same Hub instance")
    wait_for_route(args.route_port, token, args.host, source)
    def verify_review():
        proof = get_json(
            f"http://127.0.0.1:{args.to_port}/api/v1/fleet/repull/archive", token, timeout=30
        )
        if not proof.get("applied") or proof.get("review_sha256") != args.review:
            raise ValueError("candidate archive has no matching applied review")
    if not args.rollback:
        verify_review()
    endpoint = re.compile(
        rb"(?m)(^[ \t]*proxy_pass[ \t]+http://127\.0\.0\.1:)"
        + str(args.from_port).encode()
        + rb"(?=[/; \t])"
    )
    replacement, count = endpoint.subn(lambda m: m[1] + str(args.to_port).encode(), original)
    if count == 0:
        raise ValueError("current port not found in any proxy_pass directive")
    with args.backup.open("xb") as backup:
        os.fchmod(backup.fileno(), 0o600)
        backup.write(original)
        backup.flush()
        os.fsync(backup.fileno())
    command = ["nginx", "-c", str(args.nginx_config)]
    # The old backend keeps serving throughout validation and remains available
    # after reload. If the new route fails, restore the exact old include.
    try:
        atomic_write(config, replacement, stat)
        subprocess.run(command + ["-t"], check=True, timeout=12)
        subprocess.run(command + ["-s", "reload"], check=True, timeout=12)
        wait_for_route(args.route_port, token, args.host, target)
        if not args.rollback:
            verify_review()
    except (OSError, ValueError, RuntimeError, subprocess.SubprocessError, KeyboardInterrupt):
        try:
            atomic_write(config, original, stat)
            subprocess.run(command + ["-t"], check=True, timeout=12)
            subprocess.run(command + ["-s", "reload"], check=True, timeout=12)
            wait_for_route(args.route_port, token, args.host, source)
        except (OSError, ValueError, RuntimeError, subprocess.SubprocessError) as recovery:
            raise RuntimeError("switch failed and rollback could not be verified; use the saved include") from recovery
        raise RuntimeError("switch failed; previous Hub route restored and verified") from None


def main():
    cli = argparse.ArgumentParser(description=__doc__)
    cli.add_argument("--include", type=Path, required=True)
    cli.add_argument("--nginx-config", type=Path, default=Path("/etc/nginx/nginx.conf"))
    cli.add_argument("--from-port", type=int, required=True)
    cli.add_argument("--to-port", type=int, required=True)
    cli.add_argument("--route-port", type=int, required=True)
    cli.add_argument("--host", required=True)
    cli.add_argument("--token-file", type=Path, required=True)
    cli.add_argument("--backup", type=Path, required=True)
    mode = cli.add_mutually_exclusive_group(required=True)
    mode.add_argument("--review")
    mode.add_argument("--rollback", action="store_true")
    args = cli.parse_args()
    if not all(0 < p < 65536 for p in (args.from_port, args.to_port, args.route_port)):
        cli.error("ports must be in range")
    if args.review and not re.fullmatch("[a-f0-9]{64}", args.review):
        cli.error("review must be its SHA-256 checksum")
    if not args.include.is_absolute() or not args.nginx_config.is_absolute():
        cli.error("nginx include and config must be absolute paths")
    os.umask(0o077)
    try:
        token = args.token_file.read_text().strip()
        if not token:
            raise ValueError("the administrator token file is empty")
        with args.include.with_name("." + args.include.name + ".fleet.lock").open("a") as lock:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
            switch(args, token)
    except (OSError, ValueError, RuntimeError, KeyError) as error:
        cli.exit(1, f"{error}\n")
    print("Verified Hub route after nginx reload.")


if __name__ == "__main__":
    main()
