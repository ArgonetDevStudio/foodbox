#!/usr/bin/env python3
import json
import os
import pathlib
import re
import shutil
import subprocess
import tempfile
import textwrap
import time
import unittest


REPOSITORY = pathlib.Path(__file__).resolve().parents[1]
IMAGE = "ghcr.io/argonetdevstudio/foodbox@sha256:" + "a" * 64
PUBLIC_URL = "https://foodbox.example.com"
LOCKED_SNAPSHOT = ("sudo -n bash -c", "flock --wait 60 9", ".writer.lock", "db_snapshot.py")
# 2026-07-25 12:00 Asia/Seoul, outside the 08:55-09:05 notification window.
DEFAULT_EPOCH = 1785034800
VALID_DATABASE = [{"date": [2026, 7, 25], "menus": ["soup", "main", "side"], "valid": True}]


class OperationTests(unittest.TestCase):
    def setUp(self):
        self.temporary = tempfile.TemporaryDirectory()
        self.root = pathlib.Path(self.temporary.name) / "foodbox"
        self.bin = pathlib.Path(self.temporary.name) / "bin"
        self.log = pathlib.Path(self.temporary.name) / "commands.log"
        self.root.mkdir()
        self.root = self.root.resolve()
        self.bin.mkdir()
        (self.root / "db").mkdir()
        (self.root / "deploy").mkdir()
        (self.root / ".incoming" / "test" / "deploy").mkdir(parents=True)
        (self.root / ".incoming" / "test" / "scripts").mkdir()
        (self.root / ".env").write_text("CLOVA_URL=https://example.com\n", encoding="utf-8")
        (self.root / "docker-compose.yml").write_text("services:\n  backend:\n    image: legacy:local\n", encoding="utf-8")
        (self.root / "db" / "db.json").write_text(json.dumps(VALID_DATABASE), encoding="utf-8")
        (self.root / ".mock-running").write_text("true", encoding="utf-8")
        self._set_services({"backend": "running"})
        self._stage_deploy_bundle(self.root / ".incoming" / "test")
        self._write_mocks()

    def _stage_deploy_bundle(self, stage):
        (stage / "deploy").mkdir(parents=True, exist_ok=True)
        (stage / "scripts").mkdir(exist_ok=True)
        shutil.copy2(REPOSITORY / "docker-compose.yml", stage / "docker-compose.yml")
        shutil.copy2(REPOSITORY / "deploy" / "Caddyfile", stage / "deploy" / "Caddyfile")
        for name in ("deploy.sh", "rollback.sh", "job.sh", "db_snapshot.py", "db_restore.py",
                     "db_validate.py"):
            shutil.copy2(REPOSITORY / "scripts" / name, stage / "scripts" / name)

    def tearDown(self):
        self.temporary.cleanup()

    def _write_executable(self, name, source):
        path = self.bin / name
        path.write_text(textwrap.dedent(source).lstrip(), encoding="utf-8")
        path.chmod(0o755)

    def _write_mocks(self):
        self._write_executable("realpath", """
            #!/usr/bin/env python3
            import os, sys
            arguments = [argument for argument in sys.argv[1:] if argument != "-m"]
            print(os.path.realpath(arguments[-1]))
        """)
        self._write_executable("flock", """
            #!/usr/bin/env python3
            import os, sys
            arguments = sys.argv[1:]
            index = 0
            while index < len(arguments) and arguments[index].startswith("-"):
                index += 2 if arguments[index] in ("-w", "--wait", "--timeout", "-E") else 1
            command = arguments[index:]
            if command == ["9"] and "--wait" in arguments and \
                    os.environ.get("MOCK_LOCKED_SNAPSHOT_TIMEOUT"):
                raise SystemExit(1)
            if len(command) == 1 and command[0].isdigit():
                try:
                    os.fstat(int(command[0]))
                except OSError:
                    raise SystemExit(0)
                os.execv("/usr/bin/flock", ["flock", *arguments])
            if len(command) > 1:
                if command[0].endswith(".writer.lock") and os.environ.get("MOCK_LOCKED_SNAPSHOT_TIMEOUT"):
                    raise SystemExit(1)
                os.execvp(command[1], command[1:])
            raise SystemExit(0)
        """)
        self._write_executable("mv", """
            #!/usr/bin/env python3
            import os, sys
            arguments = [argument for argument in sys.argv[1:] if argument != "-T"]
            os.execv("/bin/mv", ["mv", *arguments])
        """)
        self._write_executable("rmdir", """
            #!/usr/bin/env python3
            import os, pathlib, sys
            if os.environ.get("MOCK_CLEANUP_FAIL") and any(
                    pathlib.Path(argument).name.startswith(("transaction.", "rollback."))
                    for argument in sys.argv[1:]):
                raise SystemExit(1)
            os.execv("/bin/rmdir", ["rmdir", *sys.argv[1:]])
        """)
        self._write_executable("rm", """
            #!/usr/bin/env python3
            import os, pathlib, subprocess, sys
            result = subprocess.run(["/bin/rm", *sys.argv[1:]], check=False)
            if os.environ.get("MOCK_RM_CLEANUP_FAIL") and any(
                    pathlib.Path(argument).parent.name.startswith(("transaction.", "rollback."))
                    for argument in sys.argv[1:] if not argument.startswith("-")):
                raise SystemExit(1)
            raise SystemExit(result.returncode)
        """)
        self._write_executable("sudo", """
            #!/usr/bin/env python3
            import os, pathlib, sys
            arguments = sys.argv[1:]
            with open(os.environ["MOCK_LOG"], "a", encoding="utf-8") as log:
                log.write("sudo " + " ".join(arguments) + "\\n")
            if arguments == ["-n", "true"]:
                raise SystemExit(0)
            if arguments and arguments[0] == "-n":
                arguments = arguments[1:]
            if os.environ.get("MOCK_REMOVE_LOCK_BEFORE_SNAPSHOT") and \
                    any(argument.endswith(".writer.lock") for argument in arguments):
                (pathlib.Path(os.environ["MOCK_ROOT"]) / "db" / ".writer.lock").unlink(missing_ok=True)
            if any(argument.endswith("db_snapshot.py") for argument in arguments):
                root = pathlib.Path(os.environ["MOCK_ROOT"])
                counter = root / ".snapshot-count"
                current = int(counter.read_text()) + 1 if counter.exists() else 1
                counter.write_text(str(current))
                if str(current) == os.environ.get("MOCK_SNAPSHOT_FAIL_AT"):
                    raise SystemExit(1)
            if os.environ.get("MOCK_RESTORE_FAIL") and any(
                    argument.endswith("db_restore.py") for argument in arguments):
                raise SystemExit(1)
            os.execvp(arguments[0], arguments)
        """)
        self._write_executable("sleep", """
            #!/usr/bin/env python3
            import os, pathlib, sys, time
            seconds = float(sys.argv[1])
            with open(os.environ["MOCK_LOG"], "a", encoding="utf-8") as log:
                log.write("sleep " + sys.argv[1] + "\\n")
            clock = pathlib.Path(os.environ["MOCK_ROOT"]) / ".mock-clock"
            elapsed = float(clock.read_text()) if clock.exists() else 0
            clock.write_text(str(elapsed + seconds))
            time.sleep(0.5 if seconds == 1 else 0.2 if seconds > 1 else 0)
        """)
        self._write_executable("date", """
            #!/usr/bin/env python3
            import os, pathlib, sys
            if sys.argv[1:] != ["-u", "+%%s"]:
                os.execv("/bin/date", ["date", *sys.argv[1:]])
            clock = pathlib.Path(os.environ["MOCK_ROOT"]) / ".mock-clock"
            elapsed = float(clock.read_text()) if clock.exists() else 0
            print(int(int(os.environ.get("MOCK_EPOCH", "%d")) + elapsed))
        """ % DEFAULT_EPOCH)
        self._write_executable("docker", """
            #!/usr/bin/env python3
            import json, os, pathlib, re, sys
            args = sys.argv[1:]
            root = pathlib.Path(os.environ["MOCK_ROOT"])
            with open(os.environ["MOCK_LOG"], "a", encoding="utf-8") as log:
                log.write("docker " + " ".join(args) + "\\n")
            state_path = root / ".mock-state.json"
            state = json.loads(state_path.read_text()) if state_path.exists() else {}
            images_path = root / ".mock-images.json"
            images = json.loads(images_path.read_text()) if images_path.exists() else None
            containers_path = root / ".mock-containers.json"
            containers = json.loads(containers_path.read_text()) if containers_path.exists() else {}
            volumes_path = root / ".mock-volumes.json"
            volumes = json.loads(volumes_path.read_text()) if volumes_path.exists() else []
            APP = re.compile(r"^(app(-blue|-green)?|backend)$")
            VALUE_OPTIONS = ("--wait-timeout", "--pull", "--timeout", "-t", "--tail", "--format",
                             "--filter", "--project-directory", "--env-file", "-f")

            def save():
                state_path.write_text(json.dumps(state, sort_keys=True))
                running = any(status == "running" for service, status in state.items()
                              if service != "caddy")
                (root / ".mock-running").write_text("true" if running else "false")

            def bump(name):
                path = root / name
                current = int(path.read_text()) + 1 if path.exists() else 1
                path.write_text(str(current))
                return current

            def positional(rest):
                values = []
                skip = False
                for argument in rest:
                    if skip:
                        skip = False
                    elif argument in VALUE_OPTIONS:
                        skip = True
                    elif not argument.startswith("-"):
                        values.append(argument)
                return values

            def compose_services():
                compose_path = pathlib.Path(args[args.index("-f") + 1])
                services = []
                in_services = False
                for line in compose_path.read_text(encoding="utf-8").splitlines():
                    if line == "services:":
                        in_services = True
                        continue
                    if in_services and line and not line.startswith(" "):
                        break
                    match = re.match(r"^  ([A-Za-z0-9_-]+):( |$)", line)
                    if in_services and match:
                        services.append(match.group(1))
                return services

            def mutate_database():
                marker = root / ".mutated"
                if marker.exists():
                    return
                marker.write_text("1")
                if os.environ.get("MOCK_ADD_ON_FIRST_UP"):
                    rows = json.loads((root / "db" / "db.json").read_text())
                    rows.append({"date": [2026, 7, 26], "menus": ["new", "menu", "row"], "valid": True})
                    (root / "db" / "db.json").write_text(json.dumps(rows))
                if os.environ.get("MOCK_CORRUPT_ONCE"):
                    (root / "db" / "db.json").write_text("[]", encoding="utf-8")
                    (root / "db" / "metadata.json").write_text('{"lastImageHash":"bad"}', encoding="utf-8")
                if os.environ.get("MOCK_MUTATE_ON_FIRST_UP"):
                    rows = json.loads((root / "db" / "db.json").read_text())
                    rows[0]["menus"][0] = "mutated"
                    (root / "db" / "db.json").write_text(json.dumps(rows), encoding="utf-8")
                if os.environ.get("MOCK_DELETE_ON_FIRST_UP"):
                    (root / "db" / "db.json").unlink()
                if os.environ.get("MOCK_INVALID_ON_FIRST_UP"):
                    (root / "db" / "db.json").write_text("{", encoding="utf-8")
                if os.environ.get("MOCK_DAMAGE_PERSISTENT_FILES_ON_FIRST_UP"):
                    (root / "db" / "db.backup.json").unlink()
                    (root / "db" / "metadata.json").write_text(
                        '{"lastImageHash":7}', encoding="utf-8")
                    (root / "db" / "future state.bin").write_bytes(b"damaged")

            def digest_name(reference):
                if "@" not in reference:
                    return reference
                repository, digest = reference.split("@", 1)
                if ":" in repository.rsplit("/", 1)[-1]:
                    repository = repository.rsplit(":", 1)[0]
                return repository + "@" + digest

            def find_image(reference):
                for image in images or []:
                    if reference == image["id"] or reference in image["names"] or \\
                            digest_name(reference) in image["names"]:
                        return image
                return None

            if args and args[0] == "compose":
                index = 1
                while index < len(args) and args[index] in ("--project-directory", "--env-file", "-f"):
                    index += 2
                command = args[index]
                rest = args[index + 1:]
                targets = positional(rest)
                if command == "config" and "--images" in rest:
                    print("ghcr.io/argonetdevstudio/foodbox@sha256:" + "a" * 64)
                    print("caddy:2-alpine@sha256:" + "b" * 64)
                elif command == "config" and "--services" in rest:
                    print("\\n".join(compose_services()))
                elif command == "stop":
                    bump(".stop-count")
                    if not os.environ.get("MOCK_STOP_UNCERTAIN"):
                        for service in targets or compose_services():
                            if service in state:
                                state[service] = "stopped"
                        save()
                elif command == "ps" and "--quiet" in rest:
                    compose_file = args[args.index("-f") + 1]
                    if os.environ.get("MOCK_RETIRED_RUNNING") and "/transaction." in compose_file:
                        print("cid-retired-running")
                    if targets:
                        service = targets[0]
                        if service in state:
                            print("cid-" + service)
                            if APP.match(service) and os.environ.get("MOCK_TWO_WRITERS"):
                                print("cid-" + service + "-2")
                    else:
                        for service in sorted(state):
                            print("cid-" + service)
                        if os.environ.get("MOCK_RUNNING_ORPHAN"):
                            print("cid-orphan")
                elif command == "up":
                    services = targets or compose_services()
                    if os.environ.get("MOCK_REMOVE_LOCK_ON_UP") and \
                            any(APP.match(service) for service in services):
                        (root / "db" / ".writer.lock").unlink(missing_ok=True)
                    others_running = any(APP.match(service) and status == "running" and
                                         service not in services for service, status in state.items())
                    for service in services:
                        state[service] = "running"
                    save()
                    if any(APP.match(service) for service in services):
                        current = bump(".up-count")
                        if not others_running:
                            mutate_database()
                        if current == 1 and os.environ.get("MOCK_FAIL_FIRST_UP"):
                            raise SystemExit(1)
                elif command == "rm":
                    for service in targets:
                        if "--stop" in rest or state.get(service) != "running":
                            state.pop(service, None)
                    save()
                elif command == "logs" and targets and APP.match(targets[0]):
                    service = targets[0]
                    bump(".logs-count")
                    if state.get(service) == "running":
                        mutate_database()
                    if state.get(service) == "running" and \\
                            service != os.environ.get("MOCK_NO_PROMOTION_SERVICE"):
                        print('{"level":"INFO","msg":"database writer lock acquired"}')
                elif command == "exec":
                    if os.environ.get("MOCK_CADDY_RELOAD_FAILURES") and \\
                            bump(".reload-count") <= int(os.environ["MOCK_CADDY_RELOAD_FAILURES"]):
                        raise SystemExit(1)
                    if state.get("caddy") != "running":
                        raise SystemExit(1)
            elif args[:2] == ["inspect", "--format"]:
                template = args[2]
                container = args[-1]
                if template == "{{.State.Running}}":
                    if container == "cid-retired-running":
                        print("true")
                    elif container == "cid-orphan":
                        print("true" if os.environ.get("MOCK_RUNNING_ORPHAN") else "false")
                    else:
                        service = container[len("cid-"):]
                        if service.endswith("-2"):
                            service = service[:-2]
                        print("true" if state.get(service) == "running" else "false")
                elif template == "{{.Image}}":
                    if container not in containers:
                        raise SystemExit(1)
                    print(containers[container])
            elif args[:2] == ["image", "inspect"]:
                reference = args[-1]
                image = find_image(reference)
                if "--format" not in args:
                    raise SystemExit(0 if images is None or image else 1)
                if image is None:
                    raise SystemExit(1)
                template = args[args.index("--format") + 1]
                if template == "{{.Id}}":
                    print(image["id"])
                else:
                    for name in image["names"]:
                        print(name)
            elif args[:2] == ["image", "ls"]:
                for image in images or []:
                    print(image["id"])
            elif args[:2] == ["image", "rm"]:
                images = [image for image in images or [] if image["id"] != args[-1]]
                images_path.write_text(json.dumps(images))
            elif args[:2] == ["ps", "--all"]:
                for container in containers:
                    print(container)
            elif args[:2] == ["volume", "ls"]:
                for volume in volumes:
                    print(volume)
            elif args[:2] == ["volume", "rm"]:
                volumes_path.write_text(json.dumps([volume for volume in volumes if volume != args[-1]]))
            raise SystemExit(0)
        """)
        self._write_executable("curl", """
            #!/usr/bin/env python3
            import json, os, pathlib, sys
            args = sys.argv[1:]
            output = pathlib.Path(args[args.index("--output") + 1])
            url = args[-1]
            root = pathlib.Path(os.environ["MOCK_ROOT"])
            unhealthy = os.environ.get("MOCK_UNHEALTHY_IMAGE")
            deploy_env = root / ".deploy.env"
            if unhealthy and deploy_env.exists() and unhealthy in deploy_env.read_text():
                output.write_text("unavailable", encoding="utf-8")
                print("503", end="")
                raise SystemExit(0)
            if url.endswith("/healthz"):
                health = json.loads(os.environ.get("MOCK_HEALTH_DATA", '{"ready": true}'))
                body = {"status": 200, "error": None, "data": health}
                output.write_text(json.dumps(body, separators=(",", ":")), encoding="utf-8")
            elif url.endswith("/api/menu"):
                rows = json.loads((root / "db" / "db.json").read_text(encoding="utf-8"))
                data = [{"date": f'{row["date"][0]:04d}-{row["date"][1]:02d}-{row["date"][2]:02d}',
                         "menus": row["menus"] if row["menus"] is not None else [],
                         "isValid": row["valid"]} for row in reversed(rows)]
                lunch_plan = os.environ.get("MOCK_API_LUNCH_PLAN")
                if lunch_plan:
                    for item in data:
                        item["lunchPlan"] = None
                    target = [item for item in data if item["isValid"] == (lunch_plan != "invalid")]
                    target[0]["lunchPlan"] = "외식 🍽"
                output.write_text(json.dumps({"status": 200, "error": None, "data": data},
                                             separators=(",", ":")), encoding="utf-8")
            else:
                output.write_text('<div id="app"></div>', encoding="utf-8")
            print("200", end="")
        """)

    def _environment(self, **flags):
        environment = os.environ.copy()
        environment.update({
            "FOODBOX_ROOT": str(self.root),
            "MOCK_ROOT": str(self.root),
            "MOCK_LOG": str(self.log),
            "PATH": str(self.bin) + os.pathsep + environment["PATH"],
        })
        for name, value in flags.items():
            if value:
                environment[name] = "1" if value is True else str(value)
        return environment

    def _run_deploy(self, **flags):
        return subprocess.run(
            ["bash", str(REPOSITORY / "scripts" / "deploy.sh"), IMAGE, PUBLIC_URL,
             str(self.root / ".incoming" / "test")],
            env=self._environment(**flags), text=True, capture_output=True, timeout=30,
        )

    def _run_operation_with_root(self, script, root):
        environment = self._environment()
        environment["FOODBOX_ROOT"] = root
        arguments = ["bash", str(REPOSITORY / "scripts" / script)]
        if script == "deploy.sh":
            arguments.extend([IMAGE, PUBLIC_URL, str(self.root / ".incoming" / "test")])
        elif script == "rollback.sh":
            arguments.append(PUBLIC_URL)
        else:
            arguments.extend(["status", "path-validation-test"])
        return subprocess.run(
            arguments, env=environment, text=True, capture_output=True, timeout=30,
        )

    def _root_snapshot(self):
        snapshot = []
        for path in sorted(self.root.rglob("*")):
            relative = str(path.relative_to(self.root))
            mode = path.lstat().st_mode
            if path.is_symlink():
                contents = os.readlink(path)
            elif path.is_file():
                contents = path.read_bytes()
            else:
                contents = None
            snapshot.append((relative, mode, contents))
        return snapshot

    def _set_services(self, services):
        (self.root / ".mock-state.json").write_text(json.dumps(services), encoding="utf-8")
        running = any(status == "running" for service, status in services.items()
                      if service != "caddy")
        (self.root / ".mock-running").write_text("true" if running else "false", encoding="utf-8")

    def _services(self):
        return json.loads((self.root / ".mock-state.json").read_text(encoding="utf-8"))

    def _commands(self):
        return self.log.read_text(encoding="utf-8").splitlines() if self.log.exists() else []

    def _first_command(self, *fragments):
        for index, line in enumerate(self._commands()):
            if all(fragment in line for fragment in fragments):
                return index
        self.fail(f"no command contains {fragments}")

    def _configure_go_release(self, lock=True, running="app-blue"):
        old_image = "ghcr.io/argonetdevstudio/foodbox@sha256:" + "c" * 64
        shutil.copy2(REPOSITORY / "docker-compose.yml", self.root / "docker-compose.yml")
        shutil.copy2(REPOSITORY / "deploy" / "Caddyfile", self.root / "deploy" / "Caddyfile")
        (self.root / ".deploy.env").write_text(
            f"FOODBOX_IMAGE={old_image}\nDOMAIN=foodbox.example.com\n", encoding="utf-8")
        self._set_services({running: "running", "caddy": "running"})
        if lock:
            (self.root / "db" / ".writer.lock").write_bytes(b"")
        return old_image

    def _configure_rollback_release(self, lock=True):
        current_image = self._configure_go_release(lock=lock)
        state = self.root / ".deploy-state"
        previous = state / "releases" / "release-previous"
        previous.mkdir(parents=True)
        shutil.copy2(REPOSITORY / "docker-compose.yml", previous / "docker-compose.yml")
        shutil.copy2(REPOSITORY / "deploy" / "Caddyfile", previous / "Caddyfile")
        previous_image = "ghcr.io/argonetdevstudio/foodbox@sha256:" + "d" * 64
        (previous / "deploy.env").write_text(
            f"FOODBOX_IMAGE={previous_image}\nDOMAIN=foodbox.example.com\n", encoding="utf-8")
        (state / "previous-release").write_text("release-previous\n", encoding="utf-8")
        scripts = self.root / "scripts"
        scripts.mkdir()
        for name in ("rollback.sh", "db_snapshot.py", "db_restore.py", "db_validate.py", "job.sh"):
            shutil.copy2(REPOSITORY / "scripts" / name, scripts / name)
        return current_image, previous_image

    def _run_rollback(self, **flags):
        return subprocess.run(
            ["bash", str(self.root / "scripts" / "rollback.sh"), PUBLIC_URL],
            env=self._environment(**flags), text=True, capture_output=True, timeout=30,
        )

    def test_unsafe_deployment_roots_fail_before_filesystem_or_docker_changes(self):
        unsafe_roots = (
            "/",
            "/srv",
            str(self.root.parent / "safe" / ".." / "foodbox"),
            str(self.root) + "\n/etc",
            str(self.root) + "//nested",
        )
        expected_error = (
            "FOODBOX_ROOT must be a canonical absolute path with at least two components."
        )

        for script in ("deploy.sh", "rollback.sh", "job.sh"):
            for unsafe_root in unsafe_roots:
                with self.subTest(script=script, root=repr(unsafe_root)):
                    before = self._root_snapshot()
                    result = self._run_operation_with_root(script, unsafe_root)
                    self.assertEqual(result.returncode, 2, result.stdout + result.stderr)
                    self.assertIn(expected_error, result.stderr)
                    self.assertEqual(self._root_snapshot(), before)
                    self.assertFalse(self.log.exists())

    def test_canonical_multicomponent_deployment_root_passes_path_validation(self):
        result = self._run_deploy()
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertNotIn("FOODBOX_ROOT must be", result.stderr)

        before = self._root_snapshot()
        result = self._run_operation_with_root("job.sh", str(self.root))
        self.assertEqual(result.returncode, 2, result.stdout + result.stderr)
        self.assertEqual(result.stdout.strip(), "UNKNOWN")
        self.assertNotIn("FOODBOX_ROOT must be", result.stderr)
        self.assertEqual(self._root_snapshot(), before)

    def test_workflows_validate_deployment_root_before_filesystem_setup(self):
        path_guard = "if [[ ! $DEPLOY_PATH =~ ^/[A-Za-z0-9._-]+(/[A-Za-z0-9._-]+)+$ ]]"
        canonical_guard = '[[ $(realpath -m -- "$DEPLOY_PATH") != "$DEPLOY_PATH" ]]'

        for workflow in ("deploy.yml", "rollback.yml"):
            with self.subTest(workflow=workflow):
                contents = (REPOSITORY / ".github" / "workflows" / workflow).read_text(
                    encoding="utf-8"
                )
                self.assertIn("DEPLOY_PATH: ${{ vars.DEPLOY_PATH || '/home/ubuntu/foodbox' }}", contents)
                self.assertIn(path_guard, contents)
                self.assertIn(canonical_guard, contents)
                self.assertLess(contents.index(path_guard), contents.index('mkdir -p "$HOME/.ssh"'))

    def test_workflow_durable_job_ids_are_scoped_to_run_attempt(self):
        deploy = (REPOSITORY / ".github" / "workflows" / "deploy.yml").read_text(
            encoding="utf-8"
        )
        rollback = (REPOSITORY / ".github" / "workflows" / "rollback.yml").read_text(
            encoding="utf-8"
        )

        self.assertIn(
            "printf 'DEPLOY_JOB_ID=deploy-%s-attempt-%s\\n' \"$GITHUB_RUN_ID\" \"$GITHUB_RUN_ATTEMPT\"",
            deploy,
        )
        self.assertIn(
            "printf 'DEPLOY_STAGE_ID=deploy-%s-attempt-%s\\n' \"$GITHUB_RUN_ID\" \"$GITHUB_RUN_ATTEMPT\"",
            deploy,
        )
        self.assertIn(
            "printf 'ROLLBACK_JOB_ID=rollback-%s-attempt-%s\\n' \"$GITHUB_RUN_ID\" \"$GITHUB_RUN_ATTEMPT\"",
            rollback,
        )
        self.assertNotIn("DEPLOY_JOB_ID=deploy-%s\\n", deploy)
        self.assertNotIn("ROLLBACK_JOB_ID=rollback-%s\\n", rollback)

        self.assertNotEqual("deploy-123-attempt-1", "deploy-123-attempt-2")
        self.assertNotEqual("rollback-123-attempt-1", "rollback-123-attempt-2")

    def test_first_cutover_stops_writer_after_snapshot_and_succeeds(self):
        result = self._run_deploy()
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        commands = self.log.read_text(encoding="utf-8") if self.log.exists() else ""
        self.assertLess(commands.index(" stop --timeout"), commands.index("docker run"))
        snapshots = list((self.root / "backups").glob("db-*/manifest.json"))
        self.assertEqual(len(snapshots), 1)
        self.assertEqual(json.loads((self.root / "db" / "db.json").read_text()), VALID_DATABASE)
        self.assertFalse((self.root / ".deploy-state" / "previous-release").exists())

    def test_deploy_preserves_legacy_null_menus_and_api_parity(self):
        legacy = [
            {"date": [2025, 5, 5], "menus": None, "valid": False},
            {"date": [2026, 7, 25], "menus": ["soup", "main", "side"], "valid": True},
        ]
        database = self.root / "db" / "db.json"
        database.write_text(json.dumps(legacy), encoding="utf-8")
        original = database.read_bytes()

        result = self._run_deploy()

        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertEqual(database.read_bytes(), original)
        self.assertEqual(json.loads(database.read_text(encoding="utf-8")), legacy)

    def test_deploy_accepts_lunch_plan_api_field(self):
        result = self._run_deploy(MOCK_API_LUNCH_PLAN="valid")
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)

    def test_deploy_accepts_build_version_in_health(self):
        result = self._run_deploy(MOCK_HEALTH_DATA='{"ready": true, "version": "0123abc"}')
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)

    def test_deploy_rejects_unready_versioned_health(self):
        result = self._run_deploy(MOCK_HEALTH_DATA='{"ready": false, "version": "0123abc"}')
        self.assertEqual(result.returncode, 12, result.stdout + result.stderr)

    def test_deploy_rejects_unknown_health_fields(self):
        result = self._run_deploy(MOCK_HEALTH_DATA='{"ready": true, "detail": "x"}')
        self.assertEqual(result.returncode, 12, result.stdout + result.stderr)

    def test_deploy_rejects_lunch_plan_on_invalid_menu(self):
        (self.root / "db" / "db.json").write_text(json.dumps(
            [{"date": [2026, 7, 22], "menus": ["holiday"], "valid": False}] + VALID_DATABASE), encoding="utf-8")
        result = self._run_deploy(MOCK_API_LUNCH_PLAN="invalid")
        self.assertEqual(result.returncode, 12, result.stdout + result.stderr)
        self.assertIn("API parity validation failed", result.stderr)

    def test_first_cutover_ignores_running_orphan_outside_starting_compose(self):
        result = self._run_deploy(MOCK_RUNNING_ORPHAN=True)
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertEqual((self.root / ".mock-running").read_text(), "true")

    def test_invalid_database_fails_before_stop_or_uid_change(self):
        (self.root / "db" / "db.json").write_text("{}", encoding="utf-8")
        result = self._run_deploy()
        self.assertEqual(result.returncode, 20, result.stdout + result.stderr)
        commands = self.log.read_text(encoding="utf-8") if self.log.exists() else ""
        self.assertNotIn("compose stop", commands)
        self.assertNotIn("docker run", commands)
        self.assertFalse(list((self.root / ".deploy-state").glob("transaction.*")))

    def test_deploy_blocks_unresolved_transactions_before_any_changes(self):
        state = self.root / ".deploy-state"
        state.mkdir()
        self.root.joinpath(".env").chmod(0o640)
        original_config = {
            path: path.read_bytes() if path.exists() else None
            for path in (
                self.root / ".env",
                self.root / "docker-compose.yml",
                self.root / "deploy" / "Caddyfile",
                self.root / ".deploy.env",
            )
        }
        original_database = (self.root / "db" / "db.json").read_bytes()

        for marker_name in ("transaction.crashed", "rollback.crashed"):
            with self.subTest(marker=marker_name):
                marker = state / marker_name
                marker.symlink_to(state / "missing-transaction-state")
                existing_markers = sorted(
                    path.name for pattern in ("transaction.*", "rollback.*")
                    for path in state.glob(pattern)
                )

                result = self._run_deploy()

                self.assertEqual(result.returncode, 20, result.stdout + result.stderr)
                self.assertIn("An unresolved deployment or rollback transaction exists", result.stderr)
                self.assertFalse(self.log.exists())
                self.assertFalse(list((self.root / "backups").glob("db-*")))
                self.assertFalse(list((state / "preflight-backups").glob("db-*")))
                self.assertEqual((self.root / "db" / "db.json").read_bytes(), original_database)
                for path, content in original_config.items():
                    self.assertEqual(path.read_bytes() if path.exists() else None, content)
                self.assertEqual(self.root.joinpath(".env").stat().st_mode & 0o777, 0o640)
                self.assertEqual(sorted(
                    path.name for pattern in ("transaction.*", "rollback.*")
                    for path in state.glob(pattern)
                ), existing_markers)
                marker.unlink()

    def test_first_cutover_corruption_restores_snapshot_and_stays_stopped(self):
        result = self._run_deploy(MOCK_CORRUPT_ONCE=True)
        self.assertEqual(result.returncode, 12, result.stdout + result.stderr)
        self.assertEqual(json.loads((self.root / "db" / "db.json").read_text()), VALID_DATABASE)
        self.assertFalse((self.root / "db" / "metadata.json").exists())
        rejected = list((self.root / "backups").glob("rejected-db-*/*"))
        self.assertTrue(any(path.name == "metadata.json" for path in rejected))
        self.assertEqual((self.root / ".mock-running").read_text(), "false")

    def test_first_cutover_failure_restores_config_existence_and_starts_no_runtime(self):
        original_compose = (self.root / "docker-compose.yml").read_bytes()
        original_caddy = b"legacy caddy configuration\n"
        (self.root / "deploy" / "Caddyfile").write_bytes(original_caddy)
        result = self._run_deploy(MOCK_FAIL_FIRST_UP=True)
        self.assertEqual(result.returncode, 12, result.stdout + result.stderr)
        self.assertEqual((self.root / "docker-compose.yml").read_bytes(), original_compose)
        self.assertEqual((self.root / "deploy" / "Caddyfile").read_bytes(), original_caddy)
        self.assertFalse((self.root / ".deploy.env").exists())
        self.assertEqual(json.loads((self.root / "db" / "db.json").read_text()), VALID_DATABASE)
        self.assertEqual((self.root / ".mock-running").read_text(), "false")
        self.assertFalse(list((self.root / ".deploy-state").glob("transaction.*")))

    def test_deploy_stop_uncertainty_exits_11_without_starting_target(self):
        result = self._run_deploy(MOCK_STOP_UNCERTAIN=True)
        self.assertEqual(result.returncode, 11, result.stdout + result.stderr)
        self.assertFalse((self.root / ".up-count").exists())
        self.assertEqual((self.root / ".stop-count").read_text(), "2")

    def test_deploy_never_reports_recovered_when_writer_count_is_uncertain(self):
        self._configure_go_release()
        result = self._run_deploy(MOCK_FAIL_FIRST_UP=True, MOCK_TWO_WRITERS=True)
        self.assertEqual(result.returncode, 11, result.stdout + result.stderr)

    def test_go_to_go_failure_preserves_added_rows_and_recovers_exact_release(self):
        old_image = self._configure_go_release(lock=False)
        result = self._run_deploy(MOCK_ADD_ON_FIRST_UP=True, MOCK_FAIL_FIRST_UP=True)
        self.assertEqual(result.returncode, 10, result.stdout + result.stderr)
        rows = json.loads((self.root / "db" / "db.json").read_text())
        self.assertEqual(len(rows), 2)
        self.assertEqual(rows[1]["date"], [2026, 7, 26])
        self.assertIn(f"FOODBOX_IMAGE={old_image}", (self.root / ".deploy.env").read_text())
        self.assertEqual((self.root / ".mock-running").read_text(), "true")
        self.assertFalse(list((self.root / ".deploy-state").glob("transaction.*")))

    def test_go_to_go_corruption_restores_snapshot_before_recovery(self):
        old_image = self._configure_go_release()
        result = self._run_deploy(MOCK_CORRUPT_ONCE=True)
        self.assertEqual(result.returncode, 10, result.stdout + result.stderr)
        self.assertEqual(json.loads((self.root / "db" / "db.json").read_text()), VALID_DATABASE)
        self.assertFalse((self.root / "db" / "metadata.json").exists())
        self.assertIn(f"FOODBOX_IMAGE={old_image}", (self.root / ".deploy.env").read_text())

    def test_manual_rollback_failure_restores_starting_release(self):
        current_image, _ = self._configure_rollback_release()
        result = self._run_rollback(MOCK_FAIL_FIRST_UP=True)
        self.assertEqual(result.returncode, 10, result.stdout + result.stderr)
        self.assertIn(f"FOODBOX_IMAGE={current_image}", (self.root / ".deploy.env").read_text())
        self.assertEqual((self.root / ".mock-running").read_text(), "true")
        self.assertFalse(list((self.root / ".deploy-state").glob("rollback.*")))

    def test_manual_rollback_final_snapshot_failure_restarts_only_after_baseline_check(self):
        current_image, _ = self._configure_rollback_release(lock=False)
        result = self._run_rollback(MOCK_SNAPSHOT_FAIL_AT=2)
        self.assertEqual(result.returncode, 10, result.stdout + result.stderr)
        self.assertEqual(json.loads((self.root / "db" / "db.json").read_text()), VALID_DATABASE)
        self.assertIn(f"FOODBOX_IMAGE={current_image}", (self.root / ".deploy.env").read_text())
        self.assertEqual((self.root / ".mock-running").read_text(), "true")
        self.assertEqual((self.root / ".snapshot-count").read_text(), "2")
        self.assertEqual(len(list((self.root / "backups").glob("db-*/manifest.json"))), 1)
        self.assertFalse(list((self.root / ".deploy-state").glob("rollback.*")))

    def _assert_final_snapshot_restart_damage_is_restored(self, damage_flag):
        backup_contents = b"preserved backup\n"
        metadata_contents = b'{"lastImageHash":"preserved"}\n'
        custom_contents = b"opaque future state\x00\xff"
        (self.root / "db" / "db.backup.json").write_bytes(backup_contents)
        (self.root / "db" / "metadata.json").write_bytes(metadata_contents)
        (self.root / "db" / "future state.bin").write_bytes(custom_contents)
        self._configure_rollback_release(lock=False)
        result = self._run_rollback(
            MOCK_SNAPSHOT_FAIL_AT=2,
            MOCK_DAMAGE_PERSISTENT_FILES_ON_FIRST_UP=True,
            **{damage_flag: True},
        )
        self.assertEqual(result.returncode, 11, result.stdout + result.stderr)
        self.assertEqual(json.loads((self.root / "db" / "db.json").read_text()), VALID_DATABASE)
        self.assertEqual((self.root / "db" / "db.backup.json").read_bytes(), backup_contents)
        self.assertEqual((self.root / "db" / "metadata.json").read_bytes(), metadata_contents)
        self.assertEqual((self.root / "db" / "future state.bin").read_bytes(), custom_contents)
        self.assertEqual(
            sorted(path.name for path in (self.root / "db").iterdir()),
            ["db.backup.json", "db.json", "future state.bin", "metadata.json"],
        )
        self.assertEqual((self.root / ".mock-running").read_text(), "false")
        self.assertEqual((self.root / ".snapshot-count").read_text(), "2")
        self.assertEqual(len(list((self.root / "backups").glob("db-*/manifest.json"))), 1)
        self.assertTrue(list((self.root / ".deploy-state").glob("rollback.*")))
        self.assertIn("original database snapshot was restored exactly", result.stderr)

    def test_manual_rollback_final_snapshot_failure_restores_restart_mutation(self):
        self._assert_final_snapshot_restart_damage_is_restored("MOCK_MUTATE_ON_FIRST_UP")

    def test_manual_rollback_final_snapshot_failure_restores_restart_deletion(self):
        self._assert_final_snapshot_restart_damage_is_restored("MOCK_DELETE_ON_FIRST_UP")

    def test_manual_rollback_final_snapshot_failure_restores_restart_corruption(self):
        self._assert_final_snapshot_restart_damage_is_restored("MOCK_INVALID_ON_FIRST_UP")

    def test_manual_rollback_corruption_restores_snapshot_and_starting_release(self):
        current_image, _ = self._configure_rollback_release()
        result = self._run_rollback(MOCK_CORRUPT_ONCE=True)
        self.assertEqual(result.returncode, 10, result.stdout + result.stderr)
        self.assertEqual(json.loads((self.root / "db" / "db.json").read_text()), VALID_DATABASE)
        self.assertIn(f"FOODBOX_IMAGE={current_image}", (self.root / ".deploy.env").read_text())

    def test_manual_rollback_restore_failure_exits_11_and_leaves_transaction(self):
        self._configure_rollback_release()
        result = self._run_rollback(MOCK_CORRUPT_ONCE=True, MOCK_RESTORE_FAIL=True)
        self.assertEqual(result.returncode, 11, result.stdout + result.stderr)
        self.assertEqual((self.root / ".mock-running").read_text(), "false")
        self.assertTrue(list((self.root / ".deploy-state").glob("rollback.*")))

    def test_manual_rollback_blocks_unresolved_transaction(self):
        self._configure_rollback_release()
        (self.root / ".deploy-state" / "transaction.crashed").mkdir()
        result = self._run_rollback()
        self.assertEqual(result.returncode, 20, result.stdout + result.stderr)
        self.assertFalse((self.root / ".stop-count").exists())

    def test_manual_rollback_blocks_unresolved_rollback(self):
        self._configure_rollback_release()
        (self.root / ".deploy-state" / "rollback.crashed").mkdir()
        result = self._run_rollback()
        self.assertEqual(result.returncode, 20, result.stdout + result.stderr)
        self.assertFalse((self.root / ".stop-count").exists())

    def test_manual_rollback_stop_uncertainty_exits_11_without_starting_target(self):
        self._configure_rollback_release(lock=False)
        result = self._run_rollback(MOCK_STOP_UNCERTAIN=True)
        self.assertEqual(result.returncode, 11, result.stdout + result.stderr)
        self.assertFalse((self.root / ".up-count").exists())
        self.assertEqual((self.root / ".stop-count").read_text(), "2")

    def test_manual_rollback_success_updates_reciprocal_pointer(self):
        _, previous_image = self._configure_rollback_release()
        result = self._run_rollback()
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertIn(f"FOODBOX_IMAGE={previous_image}", (self.root / ".deploy.env").read_text())
        pointer = (self.root / ".deploy-state" / "previous-release").read_text().strip()
        self.assertRegex(pointer, r"^release-[A-Za-z0-9]+$")
        self.assertNotEqual(pointer, "release-previous")
        reciprocal = self.root / ".deploy-state" / "releases" / pointer / "deploy.env"
        self.assertTrue(reciprocal.is_file())

    def test_rollback_preserves_legacy_null_menus_and_api_parity(self):
        current_image, previous_image = self._configure_rollback_release()
        legacy = [
            {"date": [2025, 5, 5], "menus": None, "valid": False},
            {"date": [2026, 7, 25], "menus": ["soup", "main", "side"], "valid": True},
        ]
        database = self.root / "db" / "db.json"
        database.write_text(json.dumps(legacy), encoding="utf-8")
        original = database.read_bytes()

        result = self._run_rollback()

        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertIn(f"FOODBOX_IMAGE={previous_image}", (self.root / ".deploy.env").read_text())
        self.assertNotEqual(previous_image, current_image)
        self.assertEqual(database.read_bytes(), original)
        self.assertEqual(json.loads(database.read_text(encoding="utf-8")), legacy)

    def test_rollback_accepts_lunch_plan_api_field(self):
        _, previous_image = self._configure_rollback_release()
        result = self._run_rollback(MOCK_API_LUNCH_PLAN="valid")
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertIn(f"FOODBOX_IMAGE={previous_image}", (self.root / ".deploy.env").read_text())

    def test_rollback_accepts_build_version_in_health(self):
        _, previous_image = self._configure_rollback_release()
        result = self._run_rollback(MOCK_HEALTH_DATA='{"ready": true, "version": "0123abc"}')
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertIn(f"FOODBOX_IMAGE={previous_image}", (self.root / ".deploy.env").read_text())

    def _assert_caddy_never_stopped(self):
        for line in self._commands():
            if " compose " in line and (" stop " in line or line.endswith(" stop")):
                self.assertRegex(line, r" (app|app-blue|app-green|backend)$", line)
            self.assertNotIn(" down", line)
        self.assertEqual(self._services().get("caddy"), "running")

    def _configure_single_app_layout(self):
        old_image = "ghcr.io/argonetdevstudio/foodbox@sha256:" + "c" * 64
        (self.root / "docker-compose.yml").write_text(
            "services:\n  app:\n    image: ${FOODBOX_IMAGE}\n"
            "  caddy:\n    image: caddy:2-alpine@sha256:" + "b" * 64 + "\n",
            encoding="utf-8")
        (self.root / "deploy" / "Caddyfile").write_text("{$DOMAIN} {\n\treverse_proxy app:8080\n}\n",
                                                        encoding="utf-8")
        (self.root / ".deploy.env").write_text(
            f"FOODBOX_IMAGE={old_image}\nDOMAIN=foodbox.example.com\n", encoding="utf-8")
        self._set_services({"app": "running", "caddy": "running"})
        return old_image

    def test_overlap_deploy_starts_standby_before_handing_over_the_writer_lock(self):
        self._configure_go_release()
        result = self._run_deploy()
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertIn("Cutover mode: overlap; target slot: app-green.", result.stdout)
        standby = self._first_command("docker compose", " up ", "app-green")
        reload = self._first_command("caddy reload")
        snapshot = self._first_command(*LOCKED_SNAPSHOT)
        stop = self._first_command("docker compose", " stop ", "app-blue")
        promotion = self._first_command("docker compose", " logs ", "app-green")
        self.assertLess(standby, reload)
        self.assertLess(reload, snapshot)
        self.assertLess(snapshot, stop)
        self.assertLess(stop, promotion)
        self.assertEqual(self._services(),
                         {"app-blue": "stopped", "app-green": "running", "caddy": "running"})
        self._assert_caddy_never_stopped()
        self.assertEqual(len(list((self.root / "backups").glob("db-*/manifest.json"))), 1)
        self.assertEqual(json.loads((self.root / "db" / "db.json").read_text()), VALID_DATABASE)
        self.assertIn(f"FOODBOX_IMAGE={IMAGE}", (self.root / ".deploy.env").read_text())
        pointer = (self.root / ".deploy-state" / "previous-release").read_text().strip()
        self.assertIn("c" * 64, (self.root / ".deploy-state" / "releases" / pointer /
                                 "deploy.env").read_text())

    def test_overlap_deploy_alternates_slots(self):
        self._configure_go_release(running="app-green")
        result = self._run_deploy()
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertIn("Cutover mode: overlap; target slot: app-blue.", result.stdout)
        self.assertEqual(self._services(),
                         {"app-blue": "running", "app-green": "stopped", "caddy": "running"})

    def test_overlap_standby_failure_removes_target_and_keeps_old_writer(self):
        old_image = self._configure_go_release()
        result = self._run_deploy(MOCK_FAIL_FIRST_UP=True)
        self.assertEqual(result.returncode, 10, result.stdout + result.stderr)
        self.assertEqual(self._services(), {"app-blue": "running", "caddy": "running"})
        self.assertFalse(any(" stop " in line and "app-blue" in line for line in self._commands()))
        self.assertFalse(any("db_snapshot.py" in line and ".writer.lock" in line
                             for line in self._commands()))
        self.assertIn(f"FOODBOX_IMAGE={old_image}", (self.root / ".deploy.env").read_text())
        self.assertEqual(json.loads((self.root / "db" / "db.json").read_text()), VALID_DATABASE)
        self.assertFalse(list((self.root / ".deploy-state").glob("transaction.*")))
        self._assert_caddy_never_stopped()

    def test_overlap_caddy_reload_failure_aborts_before_switch(self):
        old_image = self._configure_go_release()
        result = self._run_deploy(MOCK_CADDY_RELOAD_FAILURES=10)
        self.assertEqual(result.returncode, 10, result.stdout + result.stderr)
        self.assertEqual(self._services(), {"app-blue": "running", "caddy": "running"})
        self.assertIn(f"FOODBOX_IMAGE={old_image}", (self.root / ".deploy.env").read_text())
        self.assertEqual((self.root / "docker-compose.yml").read_bytes(),
                         (REPOSITORY / "docker-compose.yml").read_bytes())

    def test_overlap_old_writer_stop_uncertainty_aborts_before_switch(self):
        old_image = self._configure_go_release()
        result = self._run_deploy(MOCK_STOP_UNCERTAIN=True)
        self.assertEqual(result.returncode, 10, result.stdout + result.stderr)
        self.assertEqual(self._services(), {"app-blue": "running", "caddy": "running"})
        self.assertIn(f"FOODBOX_IMAGE={old_image}", (self.root / ".deploy.env").read_text())

    def test_overlap_failure_after_switch_restores_old_slot_and_keeps_new_rows(self):
        old_image = self._configure_go_release()
        result = self._run_deploy(MOCK_ADD_ON_FIRST_UP=True, MOCK_UNHEALTHY_IMAGE=IMAGE)
        self.assertEqual(result.returncode, 10, result.stdout + result.stderr)
        rows = json.loads((self.root / "db" / "db.json").read_text())
        self.assertEqual([row["date"] for row in rows], [[2026, 7, 25], [2026, 7, 26]])
        self.assertEqual(self._services(),
                         {"app-blue": "running", "app-green": "stopped", "caddy": "running"})
        self.assertIn(f"FOODBOX_IMAGE={old_image}", (self.root / ".deploy.env").read_text())
        self.assertFalse(list((self.root / ".deploy-state").glob("transaction.*")))
        self._assert_caddy_never_stopped()

    def test_overlap_corruption_after_switch_restores_snapshot_and_old_slot(self):
        old_image = self._configure_go_release()
        result = self._run_deploy(MOCK_CORRUPT_ONCE=True)
        self.assertEqual(result.returncode, 10, result.stdout + result.stderr)
        self.assertEqual(json.loads((self.root / "db" / "db.json").read_text()), VALID_DATABASE)
        self.assertFalse((self.root / "db" / "metadata.json").exists())
        self.assertEqual(self._services()["app-blue"], "running")
        self.assertIn(f"FOODBOX_IMAGE={old_image}", (self.root / ".deploy.env").read_text())

    def test_overlap_locked_snapshot_timeout_restores_old_slot(self):
        old_image = self._configure_go_release()
        result = self._run_deploy(MOCK_LOCKED_SNAPSHOT_TIMEOUT=True)
        self.assertEqual(result.returncode, 10, result.stdout + result.stderr)
        self.assertEqual(self._services(),
                         {"app-blue": "running", "app-green": "stopped", "caddy": "running"})
        self.assertIn(f"FOODBOX_IMAGE={old_image}", (self.root / ".deploy.env").read_text())
        self.assertEqual(json.loads((self.root / "db" / "db.json").read_text()), VALID_DATABASE)

    def test_overlap_promotion_timeout_restores_old_slot(self):
        old_image = self._configure_go_release()
        result = self._run_deploy(MOCK_NO_PROMOTION_SERVICE="app-green")
        self.assertEqual(result.returncode, 10, result.stdout + result.stderr)
        self.assertIn("app-green", result.stderr)
        self.assertEqual(self._services()["app-blue"], "running")
        self.assertNotEqual(self._services().get("app-green"), "running")
        self.assertIn(f"FOODBOX_IMAGE={old_image}", (self.root / ".deploy.env").read_text())

    def test_missing_writer_lock_uses_stop_first_without_stopping_caddy(self):
        self._configure_go_release(lock=False)
        result = self._run_deploy()
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertIn("Cutover mode: stop-first; target slot: app-green.", result.stdout)
        self.assertLess(self._first_command("docker compose", " stop ", "app-blue"),
                        self._first_command("docker compose", " up ", "app-green"))
        self.assertEqual(self._services(),
                         {"app-blue": "stopped", "app-green": "running", "caddy": "running"})
        self._assert_caddy_never_stopped()

    def test_single_app_layout_moves_to_slots_with_stop_first(self):
        self._configure_single_app_layout()
        result = self._run_deploy()
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertIn("Cutover mode: stop-first; target slot: app-blue.", result.stdout)
        self.assertEqual(self._services(), {"app-blue": "running", "caddy": "running"})
        self._assert_caddy_never_stopped()
        self._assert_only_retired_services_removed(["app"])

    def _assert_only_retired_services_removed(self, retired):
        removals = [line for line in self._commands() if " compose " in line and " rm " in line]
        self.assertEqual(len(removals), 1, removals)
        self.assertRegex(removals[0], r"-f \S+/(transaction|rollback)\.[^/ ]+/docker-compose\.yml rm ")
        self.assertNotIn("--stop", removals[0])
        self.assertTrue(removals[0].endswith(" rm --force " + " ".join(retired)), removals[0])
        self.assertFalse(any("--remove-orphans" in line for line in self._commands()))

    def test_running_retired_container_is_never_removed(self):
        self._configure_single_app_layout()
        result = self._run_deploy(MOCK_RETIRED_RUNNING=True)
        self.assertEqual(result.returncode, 11, result.stdout + result.stderr)
        self.assertIn("could not be proven stopped and removed", result.stderr)
        self.assertFalse(any(" compose " in line and " rm " in line for line in self._commands()))
        self.assertEqual(self._services(),
                         {"app": "stopped", "app-blue": "running", "caddy": "running"})
        self.assertFalse(list((self.root / ".deploy-state").glob("transaction.*")))

    def test_slot_deploys_never_remove_containers(self):
        self._configure_go_release()
        result = self._run_deploy()
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertFalse(any(" compose " in line and " rm " in line for line in self._commands()))
        self.assertFalse(any("--remove-orphans" in line for line in self._commands()))

    def _assert_notification_window_wait(self, result, before, stop):
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertRegex(result.stdout, r"Waiting 4[0-2][0-9]s until 09:05 Asia/Seoul")
        wait = next(index for index, line in enumerate(self._commands())
                    if re.fullmatch(r"sleep 4[0-2][0-9]", line))
        self.assertLess(before, wait)
        self.assertLess(wait, stop)
        clock = float((self.root / ".mock-clock").read_text())
        self.assertGreaterEqual(clock, 7 * 60)

    def test_overlap_deploy_waits_out_the_notification_window_before_the_handover(self):
        self._configure_go_release()
        # 2026-07-25 08:58 Asia/Seoul.
        result = self._run_deploy(MOCK_EPOCH=DEFAULT_EPOCH - 3 * 3600 - 2 * 60)
        self._assert_notification_window_wait(
            result, self._first_command("docker compose", " up ", "app-green"),
            self._first_command("docker compose", " stop ", "app-blue"))
        self.assertGreater(self._first_command(*LOCKED_SNAPSHOT),
                           next(index for index, line in enumerate(self._commands())
                                if re.fullmatch(r"sleep 4[0-2][0-9]", line)))

    def test_stop_first_deploy_waits_out_the_notification_window_before_stopping(self):
        self._configure_go_release(lock=False)
        result = self._run_deploy(MOCK_EPOCH=DEFAULT_EPOCH - 3 * 3600 - 2 * 60)
        self._assert_notification_window_wait(
            result, self._first_command("db_snapshot.py"),
            self._first_command("docker compose", " stop ", "app-blue"))

    def test_overlap_rollback_waits_out_the_notification_window_before_the_handover(self):
        self._configure_rollback_release()
        result = self._run_rollback(MOCK_EPOCH=DEFAULT_EPOCH - 3 * 3600 - 2 * 60)
        self._assert_notification_window_wait(
            result, self._first_command("docker compose", " up ", "app-green"),
            self._first_command("docker compose", " stop ", "app-blue"))

    def test_notification_window_boundaries(self):
        for offset, waits in ((-3 * 3600 - 5 * 60 - 1, False), (-3 * 3600 - 5 * 60, True),
                              (-3 * 3600 + 5 * 60 - 1, True), (-3 * 3600 + 5 * 60, False)):
            with self.subTest(offset=offset):
                self.log.unlink(missing_ok=True)
                (self.root / ".mock-clock").unlink(missing_ok=True)
                for leftover in (self.root / ".deploy-state").glob("releases/*"):
                    shutil.rmtree(leftover)
                (self.root / ".deploy-state" / "previous-release").unlink(missing_ok=True)
                self._configure_go_release(lock=False)
                self._stage_deploy_bundle(self.root / ".incoming" / "test")
                result = self._run_deploy(MOCK_EPOCH=DEFAULT_EPOCH + offset)
                self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
                self.assertEqual("Waiting " in result.stdout, waits, result.stdout)

    def test_overlap_deploy_never_creates_a_missing_writer_lock(self):
        old_image = self._configure_go_release()
        result = self._run_deploy(MOCK_REMOVE_LOCK_ON_UP=True)
        self.assertEqual(result.returncode, 10, result.stdout + result.stderr)
        self.assertIn("writer lock file is missing; the final snapshot never creates it", result.stderr)
        self.assertFalse((self.root / "db" / ".writer.lock").exists())
        self.assertFalse(any(" stop " in line and "app-blue" in line for line in self._commands()))
        self.assertEqual(self._services(), {"app-blue": "running", "caddy": "running"})
        self.assertIn(f"FOODBOX_IMAGE={old_image}", (self.root / ".deploy.env").read_text())

    def test_locked_snapshot_fails_instead_of_creating_a_vanished_writer_lock(self):
        old_image = self._configure_go_release()
        result = self._run_deploy(MOCK_REMOVE_LOCK_BEFORE_SNAPSHOT=True)
        self.assertEqual(result.returncode, 10, result.stdout + result.stderr)
        self.assertIn("The final writer-locked database snapshot failed.", result.stderr)
        self.assertFalse((self.root / "db" / ".writer.lock").exists())
        self.assertEqual(self._services(),
                         {"app-blue": "running", "app-green": "stopped", "caddy": "running"})
        self.assertIn(f"FOODBOX_IMAGE={old_image}", (self.root / ".deploy.env").read_text())
        self.assertEqual(json.loads((self.root / "db" / "db.json").read_text()), VALID_DATABASE)

    def test_overlap_rollback_never_creates_a_missing_writer_lock(self):
        current_image, _ = self._configure_rollback_release()
        result = self._run_rollback(MOCK_REMOVE_LOCK_ON_UP=True)
        self.assertEqual(result.returncode, 10, result.stdout + result.stderr)
        self.assertIn("writer lock file is missing; the final snapshot never creates it", result.stderr)
        self.assertFalse((self.root / "db" / ".writer.lock").exists())
        self.assertFalse(any(" stop " in line and "app-blue" in line for line in self._commands()))
        self.assertEqual(self._services(), {"app-blue": "running", "caddy": "running"})
        self.assertIn(f"FOODBOX_IMAGE={current_image}", (self.root / ".deploy.env").read_text())

    def test_single_app_layout_failure_restores_the_app_service(self):
        old_image = self._configure_single_app_layout()
        result = self._run_deploy(MOCK_FAIL_FIRST_UP=True)
        self.assertEqual(result.returncode, 10, result.stdout + result.stderr)
        self.assertEqual(self._services().get("app"), "running")
        self.assertNotEqual(self._services().get("app-blue"), "running")
        self.assertIn(f"FOODBOX_IMAGE={old_image}", (self.root / ".deploy.env").read_text())
        self.assertIn("  app:\n", (self.root / "docker-compose.yml").read_text())

    def test_overlap_rollback_hands_over_the_writer_lock(self):
        _, previous_image = self._configure_rollback_release()
        result = self._run_rollback()
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertIn("Rollback mode: overlap; target service: app-green.", result.stdout)
        self.assertLess(self._first_command("docker compose", " up ", "app-green"),
                        self._first_command(*LOCKED_SNAPSHOT))
        self.assertLess(self._first_command(*LOCKED_SNAPSHOT),
                        self._first_command("docker compose", " stop ", "app-blue"))
        self.assertEqual(self._services(),
                         {"app-blue": "stopped", "app-green": "running", "caddy": "running"})
        self.assertIn(f"FOODBOX_IMAGE={previous_image}", (self.root / ".deploy.env").read_text())
        self._assert_caddy_never_stopped()

    def test_overlap_rollback_stop_uncertainty_keeps_starting_writer(self):
        current_image, _ = self._configure_rollback_release()
        result = self._run_rollback(MOCK_STOP_UNCERTAIN=True)
        self.assertEqual(result.returncode, 10, result.stdout + result.stderr)
        self.assertEqual(self._services(), {"app-blue": "running", "caddy": "running"})
        self.assertIn(f"FOODBOX_IMAGE={current_image}", (self.root / ".deploy.env").read_text())
        self.assertFalse(list((self.root / ".deploy-state").glob("rollback.*")))

    def test_overlap_rollback_locked_snapshot_failure_restores_starting_release(self):
        current_image, _ = self._configure_rollback_release()
        result = self._run_rollback(MOCK_LOCKED_SNAPSHOT_TIMEOUT=True)
        self.assertEqual(result.returncode, 10, result.stdout + result.stderr)
        self.assertEqual(self._services()["app-blue"], "running")
        self.assertNotEqual(self._services().get("app-green"), "running")
        self.assertIn(f"FOODBOX_IMAGE={current_image}", (self.root / ".deploy.env").read_text())
        self.assertEqual(json.loads((self.root / "db" / "db.json").read_text()), VALID_DATABASE)

    def test_rollback_to_single_app_layout_stops_slot_first(self):
        _, previous_image = self._configure_rollback_release()
        previous = self.root / ".deploy-state" / "releases" / "release-previous"
        (previous / "docker-compose.yml").write_text(
            "services:\n  app:\n    image: ${FOODBOX_IMAGE}\n"
            "  caddy:\n    image: caddy:2-alpine@sha256:" + "b" * 64 + "\n",
            encoding="utf-8")
        result = self._run_rollback()
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertIn("Rollback mode: stop-first; target service: app.", result.stdout)
        self.assertEqual(self._services(), {"app": "running", "caddy": "running"})
        self.assertIn(f"FOODBOX_IMAGE={previous_image}", (self.root / ".deploy.env").read_text())
        self._assert_caddy_never_stopped()
        self._assert_only_retired_services_removed(["app-blue", "app-green"])

    def _write_retention_fixture(self):
        current_image, previous_image = self._configure_rollback_release()
        repository = "ghcr.io/argonetdevstudio/foodbox"
        current_caddy = [line.split()[1] for line in
                         (REPOSITORY / "docker-compose.yml").read_text().splitlines()
                         if line.strip().startswith("image: caddy:")][0]
        old_caddy = "caddy@sha256:" + "9" * 64
        images = [
            {"id": "sha256:" + "1" * 64, "names": [current_image]},
            {"id": "sha256:" + "2" * 64, "names": [previous_image]},
            {"id": "sha256:" + "3" * 64, "names": [repository + "@sha256:" + "e" * 64]},
            {"id": "sha256:" + "4" * 64, "names": [repository + "@sha256:" + "f" * 64]},
            {"id": "sha256:" + "5" * 64, "names": ["postgres:16"]},
            {"id": "sha256:" + "6" * 64, "names": [current_caddy.replace(
                current_caddy.split("@")[0], "caddy")]},
            {"id": "sha256:" + "7" * 64, "names": [old_caddy]},
            {"id": "sha256:" + "8" * 64, "names": []},
        ]
        (self.root / ".mock-images.json").write_text(json.dumps(images), encoding="utf-8")
        (self.root / ".mock-containers.json").write_text(json.dumps({
            "cid-app-blue": "sha256:" + "1" * 64,
            "cid-stopped-old": "sha256:" + "4" * 64,
        }), encoding="utf-8")
        (self.root / ".mock-volumes.json").write_text(json.dumps(
            ["a" * 64, "foodbox_caddy_data", "named-dangling"]), encoding="utf-8")
        backups = self.root / "backups"
        preflight = self.root / ".deploy-state" / "preflight-backups"
        for index in range(7):
            (backups / f"db-2026010{index}T000000Z-1").mkdir(parents=True)
            (preflight / f"db-2026010{index}T000000Z-1").mkdir(parents=True)
        (backups / "rejected-db-20260101T000000Z-1").mkdir()
        releases = self.root / ".deploy-state" / "releases"
        for name in ("release-YTosLE", "release-eAMtcx"):
            (releases / name).mkdir()
        jobs = self.root / ".deploy-state" / "jobs"
        for index in range(12):
            job = jobs / f"deploy-old-{index:02d}"
            job.mkdir(parents=True)
            (job / "status").write_text("0\n", encoding="utf-8")
            os.utime(job / "status", (1_700_000_000 + index, 1_700_000_000 + index))
        runner = self.root / "scripts" / "test-runner.sh"
        return runner

    def _run_retention_job(self, runner, exit_code):
        runner.write_text(f"#!/usr/bin/env bash\nexit {exit_code}\n", encoding="utf-8")
        runner.chmod(0o755)
        self._write_executable("flock", """
            #!/usr/bin/env python3
            import os, sys
            os.execv("/usr/bin/flock", ["flock", *sys.argv[1:]])
        """)
        job_id = f"rollback-retention-{exit_code}"
        command = ["bash", str(self.root / "scripts" / "job.sh"), "start", job_id, "rollback",
                   PUBLIC_URL, str(runner)]
        started = subprocess.run(command, env=self._environment(), text=True, capture_output=True)
        self.assertEqual(started.returncode, 0, started.stdout + started.stderr)
        status_command = ["bash", str(self.root / ".deploy-state" / "jobs" / job_id / "job.sh"),
                          "status", job_id]
        status = None
        for _ in range(200):
            status = subprocess.run(status_command, env=self._environment(), text=True,
                                    capture_output=True)
            if status.stdout.strip().startswith("EXIT:"):
                break
            time.sleep(0.05)
        self.assertEqual(status.stdout.strip(), f"EXIT:{exit_code}", status.stdout + status.stderr)
        return (self.root / ".deploy-state" / "jobs" / job_id / "output.log").read_text()

    @unittest.skipUnless(pathlib.Path("/proc/self/cmdline").is_file(), "durable jobs require Linux /proc")
    def test_successful_operation_retention_keeps_rollback_images_and_state(self):
        runner = self._write_retention_fixture()
        output = self._run_retention_job(runner, 0)
        images = {image["id"][-1] for image in
                  json.loads((self.root / ".mock-images.json").read_text())}
        # Current, digest-only previous, image used by a stopped container,
        # unrelated, current Caddy pin, and untagged non-release images stay.
        self.assertEqual(images, {"1", "2", "4", "5", "6", "8"}, output)
        self.assertFalse(any("prune" in line for line in self._commands()))
        self.assertFalse(any("--filter dangling" in line and " image " in line
                             for line in self._commands()))
        self.assertEqual(json.loads((self.root / ".mock-volumes.json").read_text()),
                         ["foodbox_caddy_data", "named-dangling"])
        backups = sorted(path.name for path in (self.root / "backups").iterdir())
        self.assertEqual(backups, ["db-20260102T000000Z-1", "db-20260103T000000Z-1",
                                   "db-20260104T000000Z-1", "db-20260105T000000Z-1",
                                   "db-20260106T000000Z-1", "rejected-db-20260101T000000Z-1"])
        self.assertEqual(len(list((self.root / ".deploy-state" / "preflight-backups").iterdir())), 5)
        self.assertEqual(sorted(path.name for path in
                                (self.root / ".deploy-state" / "releases").iterdir()),
                         ["release-previous"])
        jobs = sorted(path.name for path in (self.root / ".deploy-state" / "jobs").iterdir()
                      if path.name.startswith("deploy-old-"))
        self.assertEqual(jobs, [f"deploy-old-{index:02d}" for index in range(2, 12)])
        self.assertTrue((self.root / ".deploy-state" / "jobs" / "rollback-retention-0").is_dir())

    @unittest.skipUnless(pathlib.Path("/proc/self/cmdline").is_file(), "durable jobs require Linux /proc")
    def test_failed_operation_skips_retention(self):
        runner = self._write_retention_fixture()
        before_images = (self.root / ".mock-images.json").read_text()
        self._run_retention_job(runner, 10)
        self.assertEqual((self.root / ".mock-images.json").read_text(), before_images)
        self.assertEqual(len(list((self.root / "backups").glob("db-*"))), 7)
        self.assertEqual(len(list((self.root / ".deploy-state" / "releases").iterdir())), 3)
        self.assertFalse(any(" rm " in line for line in self._commands() if line.startswith("docker")))

    def test_writer_lock_is_not_snapshotted_validated_or_replaced(self):
        lock = self.root / "db" / ".writer.lock"
        lock.write_bytes(b"")
        inode = lock.stat().st_ino
        backups = self.root / "backups"
        backups.mkdir()
        snapshot = subprocess.check_output([
            "python3", str(REPOSITORY / "scripts" / "db_snapshot.py"),
            str(self.root / "db"), str(backups), str(os.getuid()), str(os.getgid()),
        ], text=True).strip()
        self.assertFalse((pathlib.Path(snapshot) / ".writer.lock").exists())
        self.assertNotIn(".writer.lock", (pathlib.Path(snapshot) / "manifest.json").read_text())
        (self.root / "db" / "db.json").write_text("[]", encoding="utf-8")
        subprocess.run([
            "python3", str(REPOSITORY / "scripts" / "db_restore.py"), snapshot,
            str(self.root / "db"), str(backups),
        ], check=True, capture_output=True)
        subprocess.run([
            "python3", str(REPOSITORY / "scripts" / "db_validate.py"), "--exact", snapshot,
            str(self.root / "db"),
        ], check=True)
        self.assertEqual(lock.stat().st_ino, inode)
        self.assertEqual(json.loads((self.root / "db" / "db.json").read_text()), VALID_DATABASE)

    def test_successful_deploy_cleanup_failure_exits_11(self):
        result = self._run_deploy(MOCK_CLEANUP_FAIL=True)
        self.assertEqual(result.returncode, 11, result.stdout + result.stderr)
        self.assertEqual((self.root / ".mock-running").read_text(), "true")
        self.assertTrue(list((self.root / ".deploy-state").glob("transaction.*")))

    def test_recovered_deploy_cleanup_failure_exits_11(self):
        self._configure_go_release()
        result = self._run_deploy(MOCK_FAIL_FIRST_UP=True, MOCK_CLEANUP_FAIL=True)
        self.assertEqual(result.returncode, 11, result.stdout + result.stderr)
        self.assertEqual((self.root / ".mock-running").read_text(), "true")
        self.assertTrue(list((self.root / ".deploy-state").glob("transaction.*")))

    def test_successful_rollback_cleanup_failure_exits_11(self):
        self._configure_rollback_release()
        result = self._run_rollback(MOCK_CLEANUP_FAIL=True)
        self.assertEqual(result.returncode, 11, result.stdout + result.stderr)
        self.assertEqual((self.root / ".mock-running").read_text(), "true")
        self.assertTrue(list((self.root / ".deploy-state").glob("rollback.*")))

    def test_recovered_rollback_cleanup_failure_exits_11(self):
        self._configure_rollback_release()
        result = self._run_rollback(MOCK_FAIL_FIRST_UP=True, MOCK_CLEANUP_FAIL=True)
        self.assertEqual(result.returncode, 11, result.stdout + result.stderr)
        self.assertEqual((self.root / ".mock-running").read_text(), "true")
        self.assertTrue(list((self.root / ".deploy-state").glob("rollback.*")))

    def test_deploy_rm_cleanup_failure_cannot_be_masked_by_successful_rmdir(self):
        result = self._run_deploy(MOCK_RM_CLEANUP_FAIL=True)
        self.assertEqual(result.returncode, 11, result.stdout + result.stderr)
        self.assertFalse(list((self.root / ".deploy-state").glob("transaction.*")))

    def test_early_deploy_cleanup_rm_failure_exits_11(self):
        self._configure_go_release()
        (self.root / "deploy" / "Caddyfile").unlink()
        result = self._run_deploy(MOCK_RM_CLEANUP_FAIL=True)
        self.assertEqual(result.returncode, 11, result.stdout + result.stderr)
        self.assertFalse((self.root / ".stop-count").exists())
        self.assertFalse(list((self.root / ".deploy-state").glob("transaction.*")))

    def test_rollback_rm_cleanup_failure_cannot_be_masked_by_successful_rmdir(self):
        self._configure_rollback_release()
        result = self._run_rollback(MOCK_RM_CLEANUP_FAIL=True)
        self.assertEqual(result.returncode, 11, result.stdout + result.stderr)
        self.assertFalse(list((self.root / ".deploy-state").glob("rollback.*")))

    def test_job_rejects_symlinked_stage_children_without_path_escape(self):
        scripts = self.root / "scripts"
        scripts.mkdir()
        shutil.copy2(REPOSITORY / "scripts" / "job.sh", scripts / "job.sh")
        stage = self.root / ".incoming" / "test"
        shutil.rmtree(stage / "deploy")
        victim = pathlib.Path(self.temporary.name) / "victim"
        victim.mkdir()
        victim_file = victim / "Caddyfile"
        victim_file.write_text("must remain\n", encoding="utf-8")
        (stage / "deploy").symlink_to(victim, target_is_directory=True)

        result = subprocess.run([
            "bash", str(scripts / "job.sh"), "start", "deploy-path-escape", "deploy",
            IMAGE, PUBLIC_URL, str(stage),
        ], env=self._environment(), text=True, capture_output=True, timeout=30)

        self.assertEqual(result.returncode, 2, result.stdout + result.stderr)
        self.assertEqual(victim_file.read_text(encoding="utf-8"), "must remain\n")
        self.assertFalse((self.root / ".up-count").exists())

        (stage / "deploy").unlink()
        (stage / "deploy").mkdir()
        shutil.copy2(REPOSITORY / "deploy" / "Caddyfile", stage / "deploy" / "Caddyfile")
        staged_deploy = stage / "scripts" / "deploy.sh"
        staged_deploy.unlink()
        staged_deploy.symlink_to(victim_file)
        file_result = subprocess.run([
            "bash", str(scripts / "job.sh"), "start", "deploy-file-path-escape", "deploy",
            IMAGE, PUBLIC_URL, str(stage),
        ], env=self._environment(), text=True, capture_output=True, timeout=30)
        self.assertEqual(file_result.returncode, 2, file_result.stdout + file_result.stderr)
        self.assertEqual(victim_file.read_text(encoding="utf-8"), "must remain\n")
        self.assertFalse((self.root / ".up-count").exists())

    def test_snapshot_rejects_malformed_and_symlinked_metadata(self):
        backups = self.root / "backups"
        backups.mkdir()
        metadata = self.root / "db" / "metadata.json"
        metadata.write_text('{"lastImageHash":', encoding="utf-8")
        malformed = subprocess.run([
            "python3", str(REPOSITORY / "scripts" / "db_snapshot.py"),
            str(self.root / "db"), str(backups), str(os.getuid()), str(os.getgid()),
        ], capture_output=True)
        self.assertNotEqual(malformed.returncode, 0)
        metadata.unlink()
        metadata.symlink_to(self.root / "db" / "db.json")
        symlinked = subprocess.run([
            "python3", str(REPOSITORY / "scripts" / "db_snapshot.py"),
            str(self.root / "db"), str(backups), str(os.getuid()), str(os.getgid()),
        ], capture_output=True)
        self.assertNotEqual(symlinked.returncode, 0)

    def test_snapshot_and_validation_handle_legacy_null_menus_and_reject_invalid_types(self):
        backups = self.root / "backups"
        backups.mkdir()
        database = self.root / "db" / "db.json"
        legacy = [
            {"date": [2025, 5, 5], "menus": None, "valid": False},
            {"date": [2025, 5, 6], "menus": ["soup", "main", "side"], "valid": True},
        ]
        original = json.dumps(legacy, separators=(",", ":")).encode()
        database.write_bytes(original)

        snapshot = pathlib.Path(subprocess.check_output([
            "python3", str(REPOSITORY / "scripts" / "db_snapshot.py"),
            str(self.root / "db"), str(backups), str(os.getuid()), str(os.getgid()),
        ], text=True).strip())
        self.assertEqual((snapshot / "data" / "db.json").read_bytes(), original)
        subprocess.run([
            "python3", str(REPOSITORY / "scripts" / "db_validate.py"), "--exact",
            str(snapshot), str(self.root / "db"),
        ], check=True)

        for menus in ({"unexpected": "object"}, ["soup", 7]):
            with self.subTest(menus=menus):
                database.write_text(json.dumps([{
                    "date": [2025, 5, 5], "menus": menus, "valid": False,
                }]), encoding="utf-8")
                snapshot_result = subprocess.run([
                    "python3", str(REPOSITORY / "scripts" / "db_snapshot.py"),
                    str(self.root / "db"), str(backups), str(os.getuid()), str(os.getgid()),
                ], text=True, capture_output=True)
                self.assertNotEqual(snapshot_result.returncode, 0)
                validate_result = subprocess.run([
                    "python3", str(REPOSITORY / "scripts" / "db_validate.py"),
                    str(snapshot), str(self.root / "db"),
                ], text=True, capture_output=True)
                self.assertNotEqual(validate_result.returncode, 0)

    def test_snapshot_and_restore_preserve_every_safe_regular_file_exactly(self):
        backups = self.root / "backups"
        backups.mkdir()
        custom = self.root / "db" / "future state.bin"
        custom.write_bytes(b"opaque persistent state\x00\xff")
        custom.chmod(0o640)
        snapshot = subprocess.check_output([
            "python3", str(REPOSITORY / "scripts" / "db_snapshot.py"),
            str(self.root / "db"), str(backups), str(os.getuid()), str(os.getgid()),
        ], text=True).strip()
        manifest = json.loads((pathlib.Path(snapshot) / "manifest.json").read_text())
        self.assertEqual(
            sorted(item["name"] for item in manifest["files"]),
            ["db.json", "future state.bin"],
        )

        custom.write_bytes(b"damaged")
        (self.root / "db" / "unexpected-new.dat").write_bytes(b"quarantine me")
        subprocess.run([
            "python3", str(REPOSITORY / "scripts" / "db_restore.py"), snapshot,
            str(self.root / "db"), str(backups),
        ], check=True)

        self.assertEqual(
            sorted(path.name for path in (self.root / "db").iterdir()),
            ["db.json", "future state.bin"],
        )
        self.assertEqual(custom.read_bytes(), b"opaque persistent state\x00\xff")
        self.assertEqual(custom.stat().st_mode & 0o777, 0o640)
        self.assertTrue(any(
            (path / "unexpected-new.dat").read_bytes() == b"quarantine me"
            for path in backups.glob("rejected-db-*")
            if (path / "unexpected-new.dat").is_file()
        ))
        subprocess.run([
            "python3", str(REPOSITORY / "scripts" / "db_validate.py"), "--exact",
            snapshot, str(self.root / "db"),
        ], check=True)

    def test_snapshot_rejects_unsafe_names_symlinks_hardlinks_and_special_files(self):
        backups = self.root / "backups"
        backups.mkdir()
        snapshot_command = [
            "python3", str(REPOSITORY / "scripts" / "db_snapshot.py"),
            str(self.root / "db"), str(backups), str(os.getuid()), str(os.getgid()),
        ]
        outside = pathlib.Path(self.temporary.name) / "outside"
        outside.write_text("outside", encoding="utf-8")

        unsafe_entries = (
            ("symlink", lambda path: path.symlink_to(outside)),
            ("hardlink", lambda path: os.link(self.root / "db" / "db.json", path)),
            ("fifo", lambda path: os.mkfifo(path)),
            ("unsafe-name", lambda path: path.write_text("unsafe", encoding="utf-8")),
        )
        for kind, create in unsafe_entries:
            with self.subTest(kind=kind):
                name = "unsafe\nname" if kind == "unsafe-name" else f"unsafe-{kind}"
                path = self.root / "db" / name
                create(path)
                result = subprocess.run(snapshot_command, text=True, capture_output=True)
                self.assertNotEqual(result.returncode, 0)
                path.unlink()

    def test_restore_rejects_manifest_path_traversal_before_live_changes(self):
        backups = self.root / "backups"
        backups.mkdir()
        snapshot = pathlib.Path(subprocess.check_output([
            "python3", str(REPOSITORY / "scripts" / "db_snapshot.py"),
            str(self.root / "db"), str(backups), str(os.getuid()), str(os.getgid()),
        ], text=True).strip())
        manifest_path = snapshot / "manifest.json"
        manifest = json.loads(manifest_path.read_text(encoding="utf-8"))
        manifest["files"][0]["name"] = "../escape"
        manifest_path.write_text(json.dumps(manifest), encoding="utf-8")
        original = (self.root / "db" / "db.json").read_bytes()

        result = subprocess.run([
            "python3", str(REPOSITORY / "scripts" / "db_restore.py"), str(snapshot),
            str(self.root / "db"), str(backups),
        ], text=True, capture_output=True)

        self.assertNotEqual(result.returncode, 0)
        self.assertEqual((self.root / "db" / "db.json").read_bytes(), original)
        self.assertFalse((self.root / "escape").exists())

    def test_restore_quarantines_unsafe_live_entries_without_following_them(self):
        backups = self.root / "backups"
        backups.mkdir()
        metadata = self.root / "db" / "metadata.json"
        metadata.write_text('{"lastImageHash":"original"}\n', encoding="utf-8")
        snapshot = subprocess.check_output([
            "python3", str(REPOSITORY / "scripts" / "db_snapshot.py"),
            str(self.root / "db"), str(backups), str(os.getuid()), str(os.getgid()),
        ], text=True).strip()
        outside = pathlib.Path(self.temporary.name) / "outside-live"
        outside.write_text("outside must remain", encoding="utf-8")

        corruptions = (
            ("symlink", lambda: (metadata.unlink(), metadata.symlink_to(outside))),
            ("hardlink", lambda: (metadata.unlink(), os.link(outside, metadata))),
            ("fifo", lambda: os.mkfifo(self.root / "db" / "rogue.fifo")),
        )
        for kind, corrupt in corruptions:
            with self.subTest(kind=kind):
                corrupt()
                result = subprocess.run([
                    "python3", str(REPOSITORY / "scripts" / "db_restore.py"), snapshot,
                    str(self.root / "db"), str(backups),
                ], text=True, capture_output=True)
                self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
                self.assertEqual(outside.read_text(encoding="utf-8"), "outside must remain")
                self.assertEqual(
                    sorted(path.name for path in (self.root / "db").iterdir()),
                    ["db.json", "metadata.json"],
                )
                subprocess.run([
                    "python3", str(REPOSITORY / "scripts" / "db_validate.py"), "--exact",
                    snapshot, str(self.root / "db"),
                ], check=True)

    @unittest.skipUnless(pathlib.Path("/proc/self/cmdline").is_file(), "durable jobs require Linux /proc")
    def test_deploy_job_clears_operation_owned_stage_on_start_and_reattach(self):
        scripts = self.root / "scripts"
        scripts.mkdir()
        shutil.copy2(REPOSITORY / "scripts" / "job.sh", scripts / "job.sh")
        stage = self.root / ".incoming" / "test"
        command = [
            "bash", str(scripts / "job.sh"), "start", "deploy-stage-cleanup", "deploy",
            IMAGE, PUBLIC_URL, str(stage),
        ]

        first = subprocess.run(command, env=self._environment(), text=True, capture_output=True)
        self.assertEqual(first.returncode, 0, first.stdout + first.stderr)
        self.assertFalse(stage.exists())

        status_command = [
            "bash", str(self.root / ".deploy-state" / "jobs" / "deploy-stage-cleanup" / "job.sh"),
            "status", "deploy-stage-cleanup",
        ]
        status = None
        for _ in range(200):
            status = subprocess.run(
                status_command, env=self._environment(), text=True, capture_output=True)
            if status.stdout.strip().startswith("EXIT:"):
                break
            time.sleep(0.05)
        self.assertEqual(status.stdout.strip(), "EXIT:0", status.stdout + status.stderr)

        self._stage_deploy_bundle(stage)
        repeated = subprocess.run(command, env=self._environment(), text=True, capture_output=True)
        self.assertEqual(repeated.returncode, 0, repeated.stdout + repeated.stderr)
        self.assertFalse(stage.exists())
        self.assertEqual((self.root / ".up-count").read_text(), "1")

    @unittest.skipUnless(pathlib.Path("/proc/self/cmdline").is_file(), "durable jobs require Linux /proc")
    def test_detached_job_is_idempotent_and_crash_state_is_terminal(self):
        scripts = self.root / "scripts"
        scripts.mkdir()
        for name in ("job.sh", "db_snapshot.py", "db_restore.py", "db_validate.py"):
            shutil.copy2(REPOSITORY / "scripts" / name, scripts / name)
        runner = scripts / "test-runner.sh"
        runner.write_text("#!/usr/bin/env bash\necho run >>\"$FOODBOX_ROOT/job-runs\"\n", encoding="utf-8")
        runner.chmod(0o755)
        command = ["bash", str(scripts / "job.sh"), "start", "rollback-idempotent",
                   "rollback", PUBLIC_URL, str(runner)]
        first = subprocess.run(command, env=self._environment(), text=True, capture_output=True)
        self.assertEqual(first.returncode, 0, first.stdout + first.stderr)
        status_command = ["bash", str(self.root / ".deploy-state" / "jobs" /
                                      "rollback-idempotent" / "job.sh"),
                          "status", "rollback-idempotent"]
        status = None
        for _ in range(100):
            status = subprocess.run(status_command, env=self._environment(), text=True,
                                    capture_output=True)
            if status.stdout.strip().startswith("EXIT:"):
                break
            time.sleep(0.05)
        self.assertEqual(status.stdout.strip(), "EXIT:0", status.stdout + status.stderr)
        repeated = subprocess.run(command, env=self._environment(), text=True, capture_output=True)
        self.assertEqual(repeated.returncode, 0, repeated.stdout + repeated.stderr)
        self.assertEqual((self.root / "job-runs").read_text().splitlines(), ["run"])

        crash = self.root / ".deploy-state" / "jobs" / "deploy-crashed"
        crash.mkdir()
        shutil.copy2(REPOSITORY / "scripts" / "job.sh", crash / "job.sh")
        (crash / "pid").write_text("99999999\n", encoding="utf-8")
        crashed = subprocess.run(
            ["bash", str(crash / "job.sh"), "status", "deploy-crashed"],
            env=self._environment(), text=True, capture_output=True)
        self.assertEqual(crashed.returncode, 0, crashed.stdout + crashed.stderr)
        self.assertEqual(crashed.stdout.strip(), "EXIT:21")
        self.assertEqual((crash / "status").read_text().strip(), "21")

        launch_crash = self.root / ".deploy-state" / "jobs" / "deploy-launch-crashed"
        launch_crash.mkdir()
        shutil.copy2(REPOSITORY / "scripts" / "job.sh", launch_crash / "job.sh")
        (launch_crash / "launching").write_text("launching\n", encoding="utf-8")
        launch_status = subprocess.run(
            ["bash", str(launch_crash / "job.sh"), "status", "deploy-launch-crashed"],
            env=self._environment(), text=True, capture_output=True)
        self.assertEqual(launch_status.returncode, 0, launch_status.stdout + launch_status.stderr)
        self.assertEqual(launch_status.stdout.strip(), "EXIT:21")

    @unittest.skipUnless(pathlib.Path("/proc/self/cmdline").is_file(), "durable jobs require Linux /proc")
    def test_detached_status_waits_for_terminal_publication(self):
        scripts = self.root / "scripts"
        scripts.mkdir()
        for name in ("job.sh", "db_snapshot.py", "db_restore.py", "db_validate.py"):
            shutil.copy2(REPOSITORY / "scripts" / name, scripts / name)
        runner = scripts / "test-runner.sh"
        runner.write_text("#!/usr/bin/env bash\n", encoding="utf-8")
        runner.chmod(0o755)

        self._write_executable("flock", """
            #!/usr/bin/env python3
            import os
            import sys

            os.execv("/usr/bin/flock", ["flock", *sys.argv[1:]])
        """)
        self._write_executable("mv", """
            #!/usr/bin/env python3
            import os
            import pathlib
            import sys
            import time

            arguments = sys.argv[1:]
            destination = pathlib.Path(arguments[-1])
            if destination.name == "status" and os.environ.get("BLOCK_STATUS_MOVE"):
                blocked = pathlib.Path(os.environ["STATUS_MOVE_BLOCKED"])
                if not blocked.exists():
                    pathlib.Path(os.environ["STATUS_MOVE_READY"]).write_text("ready", encoding="utf-8")
                    blocked.write_text("blocked", encoding="utf-8")
                    while not pathlib.Path(os.environ["STATUS_MOVE_RELEASE"]).exists():
                        time.sleep(0.001)
            os.execv("/bin/mv", ["mv", *arguments])
        """)
        environment = self._environment()
        environment.update({
            "BLOCK_STATUS_MOVE": "1",
            "STATUS_MOVE_BLOCKED": str(self.root / ".status-move-blocked"),
            "STATUS_MOVE_READY": str(self.root / ".status-move-ready"),
            "STATUS_MOVE_RELEASE": str(self.root / ".status-move-release"),
        })
        job_id = "rollback-status-publication"
        command = ["bash", str(scripts / "job.sh"), "start", job_id, "rollback", PUBLIC_URL, str(runner)]
        first = subprocess.run(command, env=environment, text=True, capture_output=True)
        self.assertEqual(first.returncode, 0, first.stdout + first.stderr)
        ready = self.root / ".status-move-ready"
        for _ in range(200):
            if ready.exists():
                break
            time.sleep(0.01)
        self.assertTrue(ready.exists(), "the detached runner did not reach terminal publication")

        pid_file = self.root / ".deploy-state" / "jobs" / job_id / "pid"
        pid_file.write_text("99999999\n", encoding="utf-8")
        status_command = ["bash", str(self.root / ".deploy-state" / "jobs" / job_id / "job.sh"),
                          "status", job_id]
        status_process = subprocess.Popen(
            status_command, env=environment, text=True,
            stdout=subprocess.PIPE, stderr=subprocess.PIPE,
        )
        completed_before_release = False
        try:
            try:
                stdout, stderr = status_process.communicate(timeout=0.5)
                completed_before_release = True
            except subprocess.TimeoutExpired:
                (self.root / ".status-move-release").write_text("release", encoding="utf-8")
                stdout, stderr = status_process.communicate(timeout=5)
        finally:
            (self.root / ".status-move-release").write_text("release", encoding="utf-8")
            if status_process.poll() is None:
                status_process.kill()
                status_process.wait(timeout=5)

        self.assertFalse(completed_before_release, stdout + stderr)
        self.assertEqual(status_process.returncode, 0, stdout + stderr)
        self.assertEqual(stdout.strip(), "EXIT:0")

    def test_blank_metadata_and_known_transient_file_are_valid(self):
        backups = self.root / "backups"
        backups.mkdir()
        snapshot = subprocess.check_output([
            "python3", str(REPOSITORY / "scripts" / "db_snapshot.py"),
            str(self.root / "db"), str(backups), str(os.getuid()), str(os.getgid()),
        ], text=True).strip()
        (self.root / "db" / "metadata.json").write_text("  \n", encoding="utf-8")
        (self.root / "db" / ".foodbox-writable-check-test").write_text("check", encoding="utf-8")
        subprocess.run([
            "python3", str(REPOSITORY / "scripts" / "db_validate.py"), snapshot,
            str(self.root / "db"),
        ], check=True)

    def test_events_file_created_or_changed_after_snapshot_is_valid(self):
        backups = self.root / "backups"
        backups.mkdir()
        snapshot = subprocess.check_output([
            "python3", str(REPOSITORY / "scripts" / "db_snapshot.py"),
            str(self.root / "db"), str(backups), str(os.getuid()), str(os.getgid()),
        ], text=True).strip()
        events = self.root / "db" / "events.json"
        for content in ("", "[]\n", '[{"date":[2026,12,23],"title":"Year End"},'
                                     '{"date":[2026,12,30],"title":"December Table"}]\n'):
            with self.subTest(content=content):
                events.write_text(content, encoding="utf-8")
                (self.root / "db" / ".events.json.tmp-test").write_text("partial", encoding="utf-8")
                subprocess.run([
                    "python3", str(REPOSITORY / "scripts" / "db_validate.py"), snapshot,
                    str(self.root / "db"),
                ], check=True)

    def test_malformed_events_file_is_rejected(self):
        backups = self.root / "backups"
        backups.mkdir()
        snapshot = subprocess.check_output([
            "python3", str(REPOSITORY / "scripts" / "db_snapshot.py"),
            str(self.root / "db"), str(backups), str(os.getuid()), str(os.getgid()),
        ], text=True).strip()
        events = self.root / "db" / "events.json"
        for content in (
            '[{"date":[2026,12,30],"title":',
            '{"date":[2026,12,30],"title":"x"}',
            '[{"date":[2026,12,30],"title":"x","includesLunch":true}]',
            '[{"date":[2026,12,30],"title":" \\t "}]',
            '[{"date":[2026,2,30],"title":"x"}]',
            '[{"date":[2026,12,30],"title":"x"},{"date":[2026,12,23],"title":"y"}]',
        ):
            with self.subTest(content=content):
                events.write_text(content, encoding="utf-8")
                result = subprocess.run([
                    "python3", str(REPOSITORY / "scripts" / "db_validate.py"), snapshot,
                    str(self.root / "db"),
                ], capture_output=True)
                self.assertNotEqual(result.returncode, 0)

    def test_malformed_or_symlinked_metadata_is_rejected(self):
        backups = self.root / "backups"
        backups.mkdir()
        snapshot = subprocess.check_output([
            "python3", str(REPOSITORY / "scripts" / "db_snapshot.py"),
            str(self.root / "db"), str(backups), str(os.getuid()), str(os.getgid()),
        ], text=True).strip()
        metadata = self.root / "db" / "metadata.json"
        metadata.write_text('{"lastImageHash":', encoding="utf-8")
        malformed = subprocess.run([
            "python3", str(REPOSITORY / "scripts" / "db_validate.py"), snapshot,
            str(self.root / "db"),
        ], capture_output=True)
        self.assertNotEqual(malformed.returncode, 0)
        metadata.unlink()
        metadata.symlink_to(self.root / "db" / "db.json")
        symlinked = subprocess.run([
            "python3", str(REPOSITORY / "scripts" / "db_validate.py"), snapshot,
            str(self.root / "db"),
        ], capture_output=True)
        self.assertNotEqual(symlinked.returncode, 0)


if __name__ == "__main__":
    unittest.main()
