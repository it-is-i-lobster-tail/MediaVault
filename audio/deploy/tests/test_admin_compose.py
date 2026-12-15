"""Exercise Docker Compose merging locally without a daemon, credentials or containers."""
import json
import os
from pathlib import Path
import subprocess
import unittest

COMPOSE = Path(__file__).resolve().parents[1] / "compose"


class AdminCompose(unittest.TestCase):
    def render(self, profile=None, postgres=False, **settings):
        args = ["docker", "compose", "--env-file", "/dev/null", "-f", "compose.yaml"]
        if profile:
            args.extend(["-f", f"admin-{profile}.compose.yaml"])
        if postgres:
            args.extend(["-f", "postgresql.compose.yaml"])
        return subprocess.run(
            [*args, "--profile", "tools", "config", "--format", "json"],
            cwd=COMPOSE, capture_output=True, text=True,
            env={"PATH": os.environ["PATH"], "HOME": os.environ["HOME"],
                 "NEPTONE_MEDIA_ROOT": "/test/media", "NEPTONE_PODCAST_BUNDLES": "/test/podcasts",
                 **{"NEPTONE_" + k: v for k, v in settings.items()}},
        )

    def services(self, *args, **settings):
        result = self.render(*args, **settings)
        self.assertEqual(result.returncode, 0, result.stderr)
        return json.loads(result.stdout)["services"]

    def test_private_and_legacy(self):
        base = self.services()
        self.assertNotIn("NEPTONE_ADMIN_BIND_PORT", base["api"]["environment"])
        self.assertEqual(base["console"]["environment"]["NEPTONE_CONSOLE_API"], "api:8443")
        private = self.services("private")
        self.assertEqual(private["api"]["command"], ["serve-admin"])
        self.assertEqual(private["api"]["environment"]["NEPTONE_ADMIN_BIND_PORT"], "8446")
        self.assertEqual(private["console"]["environment"]["NEPTONE_CONSOLE_API"], "api:8446")
        for client in ("console-provision", "smoke"):
            self.assertEqual(private[client]["environment"]["NEPTONE_OPERATOR_PORT"], "8446")
        ports = private["api"]["ports"] + private["console"]["ports"]
        self.assertEqual({p["target"]: p["host_ip"] for p in ports}, dict.fromkeys(range(8443, 8447), "127.0.0.1"))

    def test_postgresql(self):
        db = self.services("private", postgres=True, COMPOSE_PROJECT="postgresql-test",
                           ADMIN_API_IMAGE="api@sha256:" + "3"*64, ADMIN_CONFIG="/test/api.json",
                           ADMIN_TLS="/test/tls", DB_CERTS="/test/db-certs", DB_INIT="/test/init.json",
                           DB_BOOTSTRAP="/test/bootstrap")
        self.assertNotIn("network_mode", db["api-init"])
        self.assertEqual(set(db["api-init"]["networks"]), {"neptone"})
        self.assertEqual(db["api"]["image"], db["api-init"]["image"])
        for name, service in db.items():
            certs = [v for v in service.get("volumes", []) if v["target"] == "/db-certs"]
            if name in ("api", "api-init"):
                self.assertEqual(len(certs), 1)
                self.assertTrue(certs[0]["read_only"])
                self.assertEqual(certs[0]["source"], "/test/db-certs")
            else:
                self.assertFalse(certs)
        self.assertEqual(db["api"]["command"], ["serve-admin"])

    def test_public(self):
        settings = dict(COMPOSE_PROJECT="admin-test",
                        ADMIN_API_IMAGE="api@sha256:" + "1"*64, ADMIN_CONSOLE_IMAGE="console@sha256:" + "2"*64,
                        ADMIN_HOST_IP="192.0.2.4", SERVER_NAME="api.example.org", CONSOLE_NAME="ops.example.org",
                        ADMIN_ORIGIN="https://ops.example.org", ADMIN_CONFIG="/test/api.json",
                        ADMIN_TLS="/test/tls", ADMIN_CONSOLE_TLS="/test/console", ADMIN_OIDC="/test/oidc")
        for missing in settings:
            with self.subTest(missing=missing):
                bad = self.render("public", **{k: v for k, v in settings.items() if k != missing})
                self.assertNotEqual(bad.returncode, 0)
                self.assertIn("NEPTONE_" + missing, bad.stderr)
        serving = self.services("public", postgres=True, DB_CERTS="/test/db", DB_INIT="/test/init.json",
                                DB_BOOTSTRAP="/test/bootstrap", **settings)
        self.assertEqual(serving["api"]["command"], ["serve-admin"])
        self.assertEqual(serving["api"]["image"], serving["api-init"]["image"])
        self.assertNotIn("network_mode", serving["api-init"])
        self.assertIn("NEPTONE_CONSOLE_OIDC_CONFIG", serving["console"]["environment"])
        public = self.services("public", **settings)
        ports = public["api"]["ports"] + public["console"]["ports"]
        self.assertEqual(len(ports), 4)
        self.assertEqual({p["target"]: p["host_ip"] for p in ports},
                         {8443: "127.0.0.1", 8444: "127.0.0.1", 8445: "192.0.2.4", 8446: "192.0.2.4"})
        self.assertEqual(public["api"]["command"], ["serve-admin"])
        self.assertEqual(public["api"]["environment"]["NEPTONE_ADMIN_BIND_PORT"], "8446")
        env = public["console"]["environment"]
        self.assertEqual(env["NEPTONE_CONSOLE_API"], "api:8446")
        self.assertEqual(env["NEPTONE_CONSOLE_OIDC_CONFIG"], "/etc/neptone-oidc/oidc.json")
        self.assertNotIn("NEPTONE_CONSOLE_SECRET", env)
        for service in ("api", "console"):
            mounts = [v for v in public[service]["volumes"] if v["target"].startswith("/etc/")]
            self.assertEqual(len(mounts), 2)
            for v in mounts:
                self.assertTrue(v["read_only"])
                self.assertEqual(v["type"], "bind")
                self.assertTrue(v["source"].startswith("/test/"))


if __name__ == "__main__":
    unittest.main()
