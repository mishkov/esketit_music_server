#!/usr/bin/env python3
"""Manage the Esketit Compose deployment on a single VPS."""

import argparse
import fcntl
import getpass
import hashlib
import ipaddress
import json
import os
from pathlib import Path
import re
import secrets
import subprocess
import sys
import tempfile
import time


FILES = Path(__file__).resolve().parent
REPO = "ghcr.io/mishkov/esketit_music_server"
DEFAULT_DIRECTORY = Path("/opt/esketit-compose")
HEALTH_RESPONSE = '{"status":"ok"}'
GENRE_NETWORK = "esketit-genre"
SQLITE_HEADER = b"SQLite format 3\0"
CURL = ("curl", "--noproxy", "*", "--silent", "--show-error", "--max-time", "3")


class DeploymentError(Exception):
    pass


def public_address(value):
    address = value.strip().lower().rstrip(".")
    if address.startswith("[") and address.endswith("]"):
        address = address[1:-1]
    if "%" in address:
        raise DeploymentError("Use a public IP address without a scope ID.")
    try:
        ip = ipaddress.ip_address(address)
    except ValueError:
        labels = address.split(".")
        if (len(labels) < 2 or len(address) > 253 or not any(c.isalpha() for c in labels[-1])
                or not all(re.fullmatch(r"[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?", label)
                           for label in labels)):
            raise DeploymentError("Use a DNS hostname or a bare public IP address.") from None
        return address
    if not ip.is_global or ip.is_multicast or ip.is_reserved:
        raise DeploymentError("HTTPS setup requires a publicly reachable IP address.")
    return str(ip)


def authority(address):
    return f"[{address}]" if ":" in address else address


def caddyfile(address):
    try:
        ipaddress.ip_address(address)
    except ValueError:
        default_sni = issuer = ""
    else:
        default_sni = f"\tdefault_sni {address}\n"
        issuer = (
            "\ttls {\n"
            "\t\tissuer acme {\n"
            "\t\t\tdir https://acme-v02.api.letsencrypt.org/directory\n"
            "\t\t\tprofile shortlived\n"
            "\t\t}\n"
            "\t}\n\n"
        )
    return (
        "{\n\tadmin off\n" + default_sni + "}\n\n"
        + authority(address) + " {\n" + issuer
        + "\t@agentInternal path /api/agent-internal /api/agent-internal/*\n"
        "\trespond @agentInternal 404\n\n"
        "\treverse_proxy api:8080\n}\n"
    )


def atomic_write(path, content):
    with tempfile.NamedTemporaryFile(mode="w", dir=path.parent, delete=False) as temporary:
        staged = Path(temporary.name)
        try:
            temporary.write(content)
            temporary.flush()
            os.fsync(temporary.fileno())
            os.replace(staged, path)
        finally:
            staged.unlink(missing_ok=True)


def run(command, **options):
    return subprocess.run(command, check=True, **options)


def release_image(version, build):
    if build:
        try:
            run(["docker", "buildx", "version"], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        except subprocess.CalledProcessError:
            raise DeploymentError(
                "Buildx is required for --build. With Ubuntu's docker.io package, "
                "run sudo apt install -y docker-buildx and retry."
            ) from None
        image = f"esketit-music-local:{secrets.token_hex(8)}"
        run(["docker", "buildx", "build", "--load", "--progress=plain", "-f", FILES / "Dockerfile",
             "-t", image, FILES.parents[1]])
        return image
    if not re.fullmatch(r"[a-zA-Z0-9_][a-zA-Z0-9_.-]{0,127}", version):
        raise DeploymentError("Enter a valid release tag, such as v1.2.0.")
    tag = f"{REPO}:{version}"
    run(["docker", "pull", tag])
    output = run(["docker", "image", "inspect", "--format", "{{json .RepoDigests}}", tag],
                 stdout=subprocess.PIPE, text=True).stdout
    for digest in json.loads(output) or []:
        if digest.startswith(f"{REPO}@sha256:"):
            return digest
    raise DeploymentError(f"No registry digest was found for {tag}.")


def ensure_image(image):
    if subprocess.run(["docker", "image", "inspect", image],
                      stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL).returncode == 0:
        return
    if image.startswith(f"{REPO}@sha256:"):
        run(["docker", "pull", image])
        return
    raise DeploymentError(f"The local rollback image {image} is unavailable.")


class Deployment:
    def __init__(self, directory):
        self.directory = directory
        self.state_path = directory / "state.json"
        self.backups = directory / "backups"
        self.project = "esketit-music"
        if directory != DEFAULT_DIRECTORY:
            self.project += "-" + hashlib.sha256(os.fsencode(directory)).hexdigest()[:12]
        self.state = {}

    @property
    def url(self):
        return f"https://{authority(self.state['address'])}"

    def save(self):
        atomic_write(self.state_path, json.dumps(self.state, indent=2) + "\n")

    def compose_command(self, *args, image=None):
        env = dict(os.environ, ESKETIT_COMPOSE_DIR=str(self.directory),
                   ESKETIT_IMAGE=image or self.state["image"], ESKETIT_PUBLIC_URL=self.url)
        command = ["docker", "compose", "--project-name", self.project,
                   "--project-directory", self.directory, "--env-file", "/dev/null",
                   "-f", FILES / "compose.yaml"]
        if self.state.get("genre_network"):
            command.extend(("-f", FILES / "genre.compose.yaml"))
        command.extend(args)
        return command, env

    def compose(self, *args, image=None, **options):
        command, env = self.compose_command(*args, image=image)
        return run(command, env=env, **options)

    def probe(self, public=False):
        if public:
            host = authority(self.state["address"])
            command = [*CURL, "--fail", "--connect-to", f"{host}:443:127.0.0.1:443",
                       self.url + "/healthz"]
            env = None
        else:
            command, env = self.compose_command("exec", "-T", "api", *CURL, "--fail",
                                                "http://127.0.0.1:8080/healthz")
        response = subprocess.run(command, env=env, stdout=subprocess.PIPE,
                                  stderr=subprocess.DEVNULL, text=True)
        return response.returncode == 0 and response.stdout.strip() == HEALTH_RESPONSE

    def wait(self, public=False):
        name, timeout = ("HTTPS", 120) if public else ("API", 60)
        deadline = time.monotonic() + timeout
        while not self.probe(public=public):
            if time.monotonic() >= deadline:
                raise DeploymentError(f"{name} health check timed out. Run compose.sh status.")
            time.sleep(2)

    def start_api(self, image):
        if self.state.get("genre_network"):
            inspect = subprocess.run(["docker", "network", "inspect", GENRE_NETWORK],
                                     stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
            if inspect.returncode != 0:
                run(["docker", "network", "create", "--internal", GENRE_NETWORK])
        self.compose("up", "-d", "--no-deps", "api", image=image)
        self.wait()

    def configure_admin(self):
        if not sys.stdin.isatty():
            raise DeploymentError("Run install in an interactive SSH terminal to create the admin.")
        users_exist = self.compose(
            "exec", "-T", "api", "sqlite3", "/data/tracks_db.sqlite",
            "SELECT EXISTS(SELECT 1 FROM users);", stdout=subprocess.PIPE, text=True,
        ).stdout.strip() == "1"
        action = "login" if users_exist else "register"
        email = input("Admin email: ").strip()
        password = getpass.getpass("Admin password: ")
        try:
            credentials = {"email": email, "password": password}
            privacy_headers = []
            if action == "register":
                policy = self.compose(
                    "exec", "-T", "api", *CURL, "--write-out", "\n%{http_code}",
                    "http://127.0.0.1:8080/api/privacy-policy", capture_output=True, text=True,
                ).stdout
                document, _, code = policy.rpartition("\n")
                if code == "200":
                    try:
                        document = json.loads(document)
                        version = document["version"]
                        markdown = document["markdown"]
                    except (ValueError, KeyError, TypeError):
                        raise DeploymentError("The server returned an invalid privacy policy.") from None
                    contact_email = input(
                        f"Privacy policy contact email (leave empty to use {email}): "
                    ).strip() or email
                    print(markdown)
                    print(f"Public privacy contact will be {contact_email}.")
                    if input("Type 'agree' to accept this server's privacy policy: ").strip().lower() != "agree":
                        raise DeploymentError("Accept the privacy policy to create the administrator.")
                    credentials["privacyPolicyContactEmail"] = contact_email
                    privacy_headers = ["-H", f"X-Privacy-Policy-Version: {version}"]
                elif code != "404":  # Images published before server privacy policies.
                    raise DeploymentError(f"Unable to read the server's privacy policy (HTTP {code}).")
            response = self.compose(
                "exec", "-T", "api", *CURL, "--fail-with-body",
                "-H", "Content-Type: application/json", *privacy_headers, "--data-binary", "@-",
                f"http://127.0.0.1:8080/api/auth/{action}",
                input=json.dumps(credentials),
                capture_output=True, text=True,
            )
        except subprocess.CalledProcessError as error:
            detail = error.stdout if error.returncode == 22 else error.stderr
            if detail and detail.strip():
                raise DeploymentError(f"Admin setup failed. {detail.strip()}") from None
            raise
        if not any(role["name"] == "admin" for role in json.loads(response.stdout)["user"]["roles"]):
            raise DeploymentError("Enter the credentials for the existing administrator.")

    def install(self, address, version, build, genre_network=False):
        address = public_address(address)
        if self.state:
            if address != self.state["address"]:
                raise DeploymentError(f"This deployment uses {self.url}.")
            if self.state["pending"]:
                raise DeploymentError("Finish the interrupted release change with rollback.")
        else:
            image = release_image(version, build)
            config = self.directory / "server.env"
            if not config.exists():
                atomic_write(config, f"AUTH_SECRET={secrets.token_hex(32)}\n"
                             "LOG_MODE=error-only\nLOG_BODIES=false\n")
            atomic_write(self.directory / "Caddyfile", caddyfile(address))
            self.state = {"address": address, "image": image, "admin_ready": False,
                          "previous": None, "pending": None}
            self.save()
        if genre_network and not self.state.get("genre_network"):
            self.state["genre_network"] = True
            self.save()
        ensure_image(self.state["image"])
        self.start_api(self.state["image"])
        if not self.state["admin_ready"]:
            self.configure_admin()
            self.state["admin_ready"] = True
            self.save()
        self.compose("up", "-d", "--no-deps", "caddy")
        self.wait(public=True)
        print(f"Server ready at {self.url}")

    def backup(self):
        self.backups.mkdir(mode=0o700, exist_ok=True)
        stamp = time.strftime("%Y%m%dT%H%M%SZ", time.gmtime())
        name = f"tracks_db.{stamp}.{secrets.token_hex(4)}.sqlite"
        temporary = self.backups / f".{name}.tmp"
        destination = self.backups / name
        try:
            with temporary.open("x+b") as output:
                self.compose("run", "--rm", "--no-deps", "-T", "--entrypoint",
                             "esketit-db", "api", "backup", stdin=subprocess.DEVNULL, stdout=output)
                output.seek(0)
                if output.read(len(SQLITE_HEADER)) != SQLITE_HEADER:
                    raise DeploymentError("The SQLite backup did not produce a database file.")
                os.fsync(output.fileno())
            os.replace(temporary, destination)
        finally:
            temporary.unlink(missing_ok=True)
        print(f"SQLite backup: {destination}", flush=True)
        return name

    def restore(self, snapshot):
        with (self.backups / snapshot).open("rb") as source:
            self.compose("run", "--rm", "--no-deps", "-T", "--entrypoint",
                         "esketit-db", "api", "restore", stdin=source)

    def change_release(self, target, restore=None):
        current = self.state["image"]
        pending = self.state["pending"]
        ensure_image(current)
        ensure_image(target)
        if restore and not (self.backups / restore).is_file():
            raise DeploymentError(f"SQLite backup is unavailable: {self.backups / restore}")
        self.compose("stop", "api")
        try:
            backup = self.backup()
            if not pending:
                self.state["pending"] = {"image": target, "backup": backup}
                self.save()
            if restore:
                self.restore(restore)
            self.start_api(target)
            self.wait(public=True)
        except (DeploymentError, subprocess.CalledProcessError, OSError):
            print("Release change failed. Trying the last active image with the current database.",
                  file=sys.stderr)
            try:
                self.start_api(current)
            except (DeploymentError, subprocess.CalledProcessError, OSError):
                print("The last active image also failed its API health check.", file=sys.stderr)
            if self.state["pending"]:
                print("Run rollback to finish recovery. The SQLite backup is available for "
                      "rollback --restore-db.", file=sys.stderr)
            raise
        if target != current:
            self.state["previous"] = {"image": current, "backup": backup}
        self.state["image"] = target
        self.state["pending"] = None
        self.save()
        print(f"Server healthy at {self.url}\nActive image: {target}")

    def update(self, version, build):
        if self.state["pending"]:
            raise DeploymentError("Finish the interrupted release change with rollback.")
        target = release_image(version, build)
        if target == self.state["image"]:
            print("That release is already installed.")
            return self.status()
        self.change_release(target)
        return 0

    def rollback(self, restore_db):
        if self.state["pending"]:
            target = self.state["image"]
            snapshot = self.state["pending"]["backup"]
        elif self.state["previous"]:
            target = self.state["previous"]["image"]
            snapshot = self.state["previous"]["backup"]
        else:
            raise DeploymentError("There is no previous release to roll back to.")
        self.change_release(target, restore=snapshot if restore_db else None)

    def status(self):
        print(f"Server URL: {self.url}\nActive image: {self.state['image']}", flush=True)
        if previous := self.state["previous"]:
            print(f"Previous image: {previous['image']}\nPre-update backup: "
                  f"{self.backups / previous['backup']}", flush=True)
        if pending := self.state["pending"]:
            print(f"Interrupted release change: {pending['image']}\nRecovery backup: "
                  f"{self.backups / pending['backup']}", flush=True)
        self.compose("ps", "--all")
        api_ok = self.probe()
        https_ok = self.probe(public=True)
        print(f"API health: {'ok' if api_ok else 'FAILED'}")
        print(f"HTTPS health (certificate verified): {'ok' if https_ok else 'FAILED'}")
        return 0 if api_ok and https_ok and self.state["admin_ready"] and not pending else 1


def parse_args():
    parser = argparse.ArgumentParser(prog="compose.sh", description=__doc__)
    commands = parser.add_subparsers(dest="command", required=True)
    install = commands.add_parser("install", aliases=["setup"], help="Install or resume setup.")
    install.add_argument("address", help="Public hostname or IP address.")
    install.add_argument("--version", default="latest", help="Published release tag.")
    install.add_argument("--build", action="store_true", help="Build the image from this checkout.")
    install.add_argument("--genre-network", action="store_true",
                         help="Connect the API to the same-VPS genre detector network.")
    update = commands.add_parser("update", help="Back up SQLite and switch to a new release.")
    update.add_argument("version", nargs="?", default="latest", help="Published release tag.")
    update.add_argument("--build", action="store_true", help="Build the image from this checkout.")
    rollback = commands.add_parser("rollback", help="Switch to the previous image.")
    rollback.add_argument("--restore-db", action="store_true",
                          help="Also restore the saved SQLite snapshot, reverting newer writes.")
    commands.add_parser("status", help="Show containers and check API and verified HTTPS.")
    return parser.parse_args()


def main():
    args = parse_args()
    os.umask(0o077)
    directory = Path(os.environ.get("ESKETIT_COMPOSE_DIR", DEFAULT_DIRECTORY)).resolve()
    deployment = Deployment(directory)
    installing = args.command in ("install", "setup")
    if installing:
        public_address(args.address)
        directory.mkdir(mode=0o700, parents=True, exist_ok=True)
    elif not deployment.state_path.is_file():
        raise DeploymentError("Run compose.sh install first.")
    with (directory / "deploy.lock").open("a") as lock:
        try:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            raise DeploymentError("Another deployment command is already running.") from None
        if deployment.state_path.exists():
            deployment.state = json.loads(deployment.state_path.read_text())
        if installing:
            deployment.install(args.address, args.version, args.build, args.genre_network)
        elif args.command == "status":
            return deployment.status()
        elif not deployment.state["admin_ready"]:
            raise DeploymentError("Finish initial setup before changing releases.")
        elif args.command == "update":
            return deployment.update(args.version, args.build)
        else:
            deployment.rollback(args.restore_db)
    return 0


if __name__ == "__main__":
    try:
        sys.exit(main())
    except (DeploymentError, subprocess.CalledProcessError, OSError, ValueError) as error:
        print(error, file=sys.stderr)
        sys.exit(1)
    except (KeyboardInterrupt, EOFError):
        print("\nInterrupted. Run status to see the deployment state.", file=sys.stderr)
        sys.exit(1)
