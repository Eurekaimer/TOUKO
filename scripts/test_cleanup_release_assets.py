import importlib.util
from pathlib import Path
import unittest


def _load_module():
    path = Path(__file__).with_name("cleanup-release-assets.py")
    spec = importlib.util.spec_from_file_location("cleanup_release_assets", path)
    assert spec and spec.loader
    module = importlib.util.module_from_spec(spec)
    import sys

    sys.modules[spec.name] = module
    spec.loader.exec_module(module)
    return module


mod = _load_module()


def _complete_assets(version_no_v: str, start_id: int = 100) -> list[dict]:
    assets = []
    next_id = start_id
    for target in mod.DEFAULT_REQUIRED_TARGETS:
        ext = ".zip" if target.startswith("windows_") else ".tar.gz"
        for suffix in (ext, ".sha256"):
            assets.append(
                {
                    "id": next_id,
                    "name": f"touko_{version_no_v}_{target}{suffix}",
                    "size": 1024,
                    "state": "uploaded",
                }
            )
            next_id += 1
    return assets


class FakeGitHubClient:
    def __init__(self, releases: list[dict], assets_by_release: dict[int, list[dict]], *, delete_errors: dict[int, mod.APIError] | None = None, page_size: int = 100):
        self.releases = releases
        self.assets_by_release = assets_by_release
        self.delete_errors = delete_errors or {}
        self.page_size = page_size
        self.get_calls: list[str] = []
        self.delete_calls: list[str] = []

    def get_json(self, path: str):
        self.get_calls.append(path)
        base, _, query = path.partition("?")
        params = dict(p.split("=", 1) for p in query.split("&") if "=" in p)
        page = int(params.get("page", "1"))
        per_page = int(params.get("per_page", str(self.page_size)))
        start = (page - 1) * per_page
        end = start + per_page

        if base.endswith("/releases"):
            return self.releases[start:end]
        if "/releases/" in base and base.endswith("/assets"):
            rel_id = int(base.split("/releases/")[1].split("/")[0])
            return self.assets_by_release.get(rel_id, [])[start:end]
        raise AssertionError(f"Unexpected GET path: {path}")

    def delete(self, path: str) -> int:
        mod._assert_safe_asset_delete_path(path)
        self.delete_calls.append(path)
        asset_id = int(path.rsplit("/", 1)[-1])
        if asset_id in self.delete_errors:
            raise self.delete_errors[asset_id]
        for rel_id, items in self.assets_by_release.items():
            self.assets_by_release[rel_id] = [a for a in items if a["id"] != asset_id]
        return 204


class TagParsingTests(unittest.TestCase):
    def test_valid_channels_and_semver_ordering(self):
        tags = [
            "v0.2.0",
            "v0.10.0",
            "v1.0.0-alpha",
            "v1.0.0-alpha.2",
            "v1.0.0-alpha.10",
            "v1.0.0-alpha.rc1",
            "v1.0.0-beta.1",
            "v1.0.0-beta.2",
            "v1.0.0-beta.10",
        ]
        parsed = {t: mod.parse_release_tag(t) for t in tags}
        for t, p in parsed.items():
            self.assertIsNotNone(p, t)

        self.assertEqual(parsed["v0.2.0"].channel, "stable")
        self.assertEqual(parsed["v1.0.0-alpha.2"].channel, "alpha")
        self.assertEqual(parsed["v1.0.0-beta.10"].channel, "beta")

        # Numeric SemVer order (not lexicographical string sort!)
        self.assertLess(parsed["v0.2.0"], parsed["v0.10.0"])
        self.assertLess(parsed["v1.0.0-alpha"], parsed["v1.0.0-alpha.2"])
        self.assertLess(parsed["v1.0.0-alpha.2"], parsed["v1.0.0-alpha.10"])
        self.assertLess(parsed["v1.0.0-alpha.10"], parsed["v1.0.0-alpha.rc1"])
        self.assertLess(parsed["v1.0.0-beta.2"], parsed["v1.0.0-beta.10"])

    def test_unrecognized_tags_return_none(self):
        invalid = [
            "",
            "0.2.0",
            "v1.0",
            "v01.2.3",
            "v1.0.0-rc.1",
            "v1.0.0-alpha.01",
            "v1.0.0-nightly",
            "release-2026",
        ]
        for bad in invalid:
            self.assertIsNone(mod.parse_release_tag(bad), bad)

    def test_delete_path_guardrail_rejects_releases_and_tags(self):
        mod._assert_safe_asset_delete_path("/repos/Eurekaimer/TOUKO/releases/assets/12345")
        for forbidden in (
            "/repos/Eurekaimer/TOUKO/releases/12345",
            "/repos/Eurekaimer/TOUKO/git/refs/tags/v0.2.0",
            "/repos/Eurekaimer/TOUKO/releases/assets/abc",
        ):
            with self.assertRaises(ValueError):
                mod._assert_safe_asset_delete_path(forbidden)


class CleanupBehaviorTests(unittest.TestCase):
    def test_three_channels_isolated_and_dry_run_makes_no_deletes(self):
        releases = [
            {"id": 1, "tag_name": "v0.2.0", "draft": False, "immutable": False},
            {"id": 2, "tag_name": "v0.10.0", "draft": False, "immutable": False},
            {"id": 3, "tag_name": "v1.0.0-alpha.2", "draft": False, "immutable": False},
            {"id": 4, "tag_name": "v1.0.0-alpha.10", "draft": False, "immutable": False},
            {"id": 5, "tag_name": "v1.0.0-beta.1", "draft": False, "immutable": False},
            {"id": 6, "tag_name": "v1.0.0-beta.2", "draft": False, "immutable": False},
            {"id": 7, "tag_name": "v1.1.0", "draft": True, "immutable": False},
            {"id": 8, "tag_name": "v0.1.0-rc.1", "draft": False, "immutable": False},
            {"id": 9, "tag_name": "v0.1.0", "draft": False, "immutable": True},
        ]
        assets = {
            1: _complete_assets("0.2.0", 100),
            2: _complete_assets("0.10.0", 200),
            3: _complete_assets("1.0.0-alpha.2", 300),
            4: _complete_assets("1.0.0-alpha.10", 400),
            5: _complete_assets("1.0.0-beta.1", 500),
            6: _complete_assets("1.0.0-beta.2", 600),
            7: _complete_assets("1.1.0", 700),
            8: _complete_assets("0.1.0-rc.1", 800),
            9: _complete_assets("0.1.0", 900),
        }
        client = FakeGitHubClient(releases, assets)

        dry = mod.run_cleanup(client, "Eurekaimer/TOUKO", dry_run=True)
        self.assertEqual(client.delete_calls, [])
        self.assertEqual(dry.channels["stable"].kept_tag, "v0.10.0")
        self.assertEqual(dry.channels["alpha"].kept_tag, "v1.0.0-alpha.10")
        self.assertEqual(dry.channels["beta"].kept_tag, "v1.0.0-beta.2")
        self.assertEqual({a.tag for a in dry.channels["stable"].actions}, {"v0.2.0"})
        self.assertEqual({a.tag for a in dry.channels["alpha"].actions}, {"v1.0.0-alpha.2"})
        self.assertEqual({a.tag for a in dry.channels["beta"].actions}, {"v1.0.0-beta.1"})
        self.assertIn(("v0.1.0", "immutable"), dry.channels["stable"].skipped_releases)
        self.assertIn(("v1.1.0", "draft"), dry.skipped_global)
        self.assertIn(("v0.1.0-rc.1", "unrecognized_tag"), dry.skipped_global)

        # Live execution scoped only to beta via expected_tag leaves stable and alpha untouched.
        live_beta = mod.run_cleanup(
            client,
            "Eurekaimer/TOUKO",
            dry_run=False,
            expected_tag="v1.0.0-beta.2",
        )
        self.assertEqual(list(live_beta.channels.keys()), ["beta"])
        self.assertEqual(len(client.delete_calls), 10)
        self.assertTrue(all("/releases/assets/" in p for p in client.delete_calls))
        # Old stable and alpha assets must still exist.
        self.assertEqual(len(assets[1]), 10)
        self.assertEqual(len(assets[3]), 10)
        # Latest beta assets must still exist; old beta assets are gone.
        self.assertEqual(len(assets[6]), 10)
        self.assertEqual(len(assets[5]), 0)

        # Idempotent second run does zero deletes.
        prev_calls = len(client.delete_calls)
        second = mod.run_cleanup(
            client,
            "Eurekaimer/TOUKO",
            dry_run=False,
            expected_tag="v1.0.0-beta.2",
        )
        self.assertEqual(len(client.delete_calls), prev_calls)
        self.assertEqual(second.channels["beta"].actions, [])

    def test_incomplete_latest_halts_only_affected_channel(self):
        releases = [
            {"id": 1, "tag_name": "v0.1.0", "draft": False, "immutable": False},
            {"id": 2, "tag_name": "v0.2.0", "draft": False, "immutable": False},
            {"id": 3, "tag_name": "v1.0.0-beta.1", "draft": False, "immutable": False},
            {"id": 4, "tag_name": "v1.0.0-beta.2", "draft": False, "immutable": False},
        ]
        # Latest stable is missing one checksum; beta is complete.
        broken_stable = _complete_assets("0.2.0", 200)[:-1]
        assets = {
            1: _complete_assets("0.1.0", 100),
            2: broken_stable,
            3: _complete_assets("1.0.0-beta.1", 300),
            4: _complete_assets("1.0.0-beta.2", 400),
        }
        client = FakeGitHubClient(releases, assets)
        report = mod.run_cleanup(client, "Eurekaimer/TOUKO", dry_run=False)

        self.assertIsNotNone(report.channels["stable"].halted_reason)
        self.assertEqual(len(assets[1]), 10)  # Old stable preserved!
        self.assertIsNone(report.channels["beta"].halted_reason)
        self.assertEqual(len(assets[3]), 0)  # Old beta cleaned!

    def test_pagination_across_many_releases(self):
        releases = []
        assets = {}
        for i in range(1, 106):
            releases.append(
                {"id": i, "tag_name": f"v0.{i}.0", "draft": False, "immutable": False}
            )
            assets[i] = (
                _complete_assets(f"0.{i}.0", i * 100)
                if i == 105
                else [{"id": i * 100, "name": f"old_{i}.tar.gz", "size": 50, "state": "uploaded"}]
            )
        client = FakeGitHubClient(releases, assets)
        report = mod.run_cleanup(client, "Eurekaimer/TOUKO", dry_run=True)
        self.assertEqual(report.channels["stable"].kept_tag, "v0.105.0")
        self.assertEqual(len(report.channels["stable"].actions), 104)
        self.assertTrue(any("page=2" in call for call in client.get_calls))

    def test_404_is_idempotent_and_immutable_delete_error_skips_release(self):
        releases = [
            {"id": 1, "tag_name": "v0.1.0", "draft": False, "immutable": False},
            {"id": 2, "tag_name": "v0.2.0", "draft": False, "immutable": False},
            {"id": 3, "tag_name": "v0.3.0", "draft": False, "immutable": False},
        ]
        assets = {
            1: [{"id": 11, "name": "a.tar.gz", "size": 10, "state": "uploaded"}],
            2: [{"id": 21, "name": "b.tar.gz", "size": 10, "state": "uploaded"}],
            3: _complete_assets("0.3.0", 300),
        }
        client = FakeGitHubClient(
            releases,
            assets,
            delete_errors={
                11: mod.APIError(404, "Not Found"),
                21: mod.APIError(422, "Cannot modify immutable release"),
            },
        )
        report = mod.run_cleanup(client, "Eurekaimer/TOUKO", dry_run=False)
        statuses = {a.asset_id: a.status for a in report.channels["stable"].actions}
        self.assertEqual(statuses[11], "already_deleted")
        self.assertEqual(statuses[21], "skipped_immutable")
        self.assertIn(("v0.2.0", "immutable"), report.channels["stable"].skipped_releases)


if __name__ == "__main__":
    unittest.main()
