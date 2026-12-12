import base64
import copy
from pathlib import Path
import subprocess
import unittest

import yaml


ROOT = Path(__file__).resolve().parents[2]
CHART = ROOT / "deploy/charts/cbom-repository"
CBOM_SECRET = "external-cbom-credentials"
GENERATED_SECRET = "cbom-repository-secret"
EXTERNAL_ENDPOINT = "https://s3.example.invalid"


def render(values):
    result = subprocess.run(
        ["helm", "template", "cbom-test", str(CHART), "--namespace", "cbom-test", "--is-upgrade", "-f", "-"],
        input=yaml.safe_dump(values), text=True, capture_output=True, check=True,
    )
    documents = [doc for doc in yaml.safe_load_all(result.stdout) if doc]
    objects = {(doc["kind"], doc["metadata"]["name"]): doc for doc in documents}
    if len(objects) != len(documents):
        raise AssertionError("duplicate rendered resource identity")
    return objects


def external_values():
    return {"cbomRepo": {"endpoint": EXTERNAL_ENDPOINT, "accessKey": "synthetic-cbom-user",
                         "secretKey": "synthetic-cbom-password"}}


def pod_spec(objects):
    return objects[("Deployment", "cbom-repository-deployment")]["spec"]["template"]["spec"]


def cbom_env(objects):
    return {item["name"]: item for item in pod_spec(objects)["containers"][0]["env"]}


class ExistingSecretsTest(unittest.TestCase):
    def assert_cbom_references(self, objects, secret):
        env = cbom_env(objects)
        for name, key in (("APP_S3_ACCESS_KEY", "access_key"), ("APP_S3_SECRET_KEY", "secret_key")):
            self.assertEqual(env[name], {"name": name, "valueFrom": {"secretKeyRef": {"name": secret, "key": key}}})

    def assert_external_only(self, objects):
        for kind, name in objects:
            self.assertNotIn(kind, {"StatefulSet", "PersistentVolumeClaim"})
            self.assertFalse(name.startswith("minio-"), (kind, name))
        self.assertNotIn("create-bucket", {init["name"] for init in pod_spec(objects).get("initContainers", [])})

    def test_literal_credentials_generate_repository_secret(self):
        values = external_values()
        objects = render(values)
        data = objects[("Secret", GENERATED_SECRET)]["data"]
        self.assertEqual({key: base64.b64decode(value).decode() for key, value in data.items()}, {
            "access_key": values["cbomRepo"]["accessKey"], "secret_key": values["cbomRepo"]["secretKey"]})
        self.assert_cbom_references(objects, GENERATED_SECRET)
        self.assert_external_only(objects)

    def test_existing_secret_suppresses_generated_credentials(self):
        values = external_values()
        values["cbomRepo"]["existingSecret"] = CBOM_SECRET
        objects = render(values)
        self.assertNotIn(("Secret", GENERATED_SECRET), objects)
        self.assert_cbom_references(objects, CBOM_SECRET)
        serialized = yaml.safe_dump(list(objects.values()))
        for key in ("accessKey", "secretKey"):
            literal = values["cbomRepo"][key]
            self.assertNotIn(literal, serialized)
            self.assertNotIn(base64.b64encode(literal.encode()).decode(), serialized)

    def test_existing_secret_accepts_omitted_and_null_literals(self):
        for literal in ("omitted", None):
            with self.subTest(literal=literal):
                values = {"cbomRepo": {"endpoint": EXTERNAL_ENDPOINT, "existingSecret": CBOM_SECRET}}
                if literal is None:
                    values["cbomRepo"].update(accessKey=None, secretKey=None)
                objects = render(values)
                self.assertNotIn(("Secret", GENERATED_SECRET), objects)
                self.assert_cbom_references(objects, CBOM_SECRET)

    def test_existing_secret_preserves_other_behavior_and_user_init_containers(self):
        init = {"name": "custom-init", "image": "example.invalid/custom:1", "args": ["setup"]}
        for scope in ("global", "repository"):
            with self.subTest(scope=scope):
                values = external_values()
                init_values = values.setdefault("global", {}) if scope == "global" else values
                init_values["initContainers"] = [init]
                values["additionalEnv"] = {"variables": [{"name": "CUSTOM_ENV", "value": "synthetic"}]}
                values["image"] = {"digest": "sha256:" + "a" * 64}
                before = render(values)
                external = copy.deepcopy(values)
                external["cbomRepo"]["existingSecret"] = CBOM_SECRET
                after = render(external)
                self.assertEqual(pod_spec(after)["initContainers"], [init])
                self.assert_external_only(after)
                del before[("Secret", GENERATED_SECRET)]
                for name in ("APP_S3_ACCESS_KEY", "APP_S3_SECRET_KEY"):
                    cbom_env(after)[name]["valueFrom"]["secretKeyRef"]["name"] = GENERATED_SECRET
                self.assertEqual(before, after)

    def test_existing_secret_must_differ_from_previous_chart_secret(self):
        values = external_values()
        values["cbomRepo"]["existingSecret"] = GENERATED_SECRET
        with self.assertRaises(subprocess.CalledProcessError) as error:
            render(values)
        self.assertIn(f"cbomRepo.existingSecret must differ from {GENERATED_SECRET}", error.exception.stderr)

    def test_empty_existing_secret_preserves_generated_secret(self):
        values = external_values()
        before = render(values)
        values["cbomRepo"]["existingSecret"] = ""
        self.assertEqual(before, render(values))

    def test_old_disabled_minio_values_are_safe(self):
        values = external_values()
        values["cbomRepo"]["existingSecret"] = CBOM_SECRET
        before = render(values)
        values["minio"] = {"enabled": False, "existingSecret": "obsolete-minio-secret"}
        self.assertEqual(render(values), before)
        self.assert_external_only(before)
        self.assertNotIn("initContainers", pod_spec(before))

    def test_old_enabled_minio_values_require_migration_before_upgrade(self):
        for override in ({}, {"cbomRepo": {"endpoint": EXTERNAL_ENDPOINT}}):
            with self.subTest(override=override), self.assertRaises(subprocess.CalledProcessError) as error:
                render({"minio": {"enabled": True}, **override})
            self.assertIn("Bundled MinIO has been removed", error.exception.stderr)
            self.assertIn("Migrate its data to external S3", error.exception.stderr)

    def test_explicit_external_and_aws_endpoints_pass_through(self):
        for endpoint, path_style in ((EXTERNAL_ENDPOINT, True), ("", False)):
            with self.subTest(endpoint=endpoint):
                values = external_values()
                values["cbomRepo"].update(endpoint=endpoint, region="us-east-1", bucket="synthetic", usePathStyle=path_style)
                objects = render(values)
                env = cbom_env(objects)
                self.assertEqual(env["APP_S3_ENDPOINT"]["value"], endpoint)
                self.assertEqual(env["APP_S3_REGION"]["value"], "us-east-1")
                self.assertEqual(env["APP_S3_BUCKET"]["value"], "synthetic")
                self.assertEqual(env["APP_S3_USE_PATH_STYLE"]["value"], str(path_style).lower())
                self.assert_external_only(objects)

    def test_missing_null_and_non_string_endpoints_require_configuration(self):
        for values in ({}, {"cbomRepo": {"endpoint": None}}, {"cbomRepo": {"endpoint": True}}):
            with self.subTest(values=values), self.assertRaises(subprocess.CalledProcessError) as error:
                render(values)
            self.assertIn("cbomRepo.endpoint must be set", error.exception.stderr)

    def test_blank_bucket_and_region_require_configuration(self):
        for key in ("bucket", "region"):
            with self.subTest(key=key):
                values = external_values()
                values["cbomRepo"][key] = " "
                with self.assertRaises(subprocess.CalledProcessError) as error:
                    render(values)
                self.assertIn(f"cbomRepo.{key} must", error.exception.stderr)


if __name__ == "__main__":
    unittest.main()
