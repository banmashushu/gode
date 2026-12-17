#!/usr/bin/env python3
"""Check the two SDKs and replay local example packages. Only run on trusted trees."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import runpy
import subprocess
import sys
import tempfile

HOST = Path(__file__).resolve().parents[1]


# Host-only tests that validate fixtures stored under gode/docs/plugin-extension/.
HOST_ONLY_SDK_FILES = {"extensions_test.go", "grid_wire_test.go"}
REQUIRED_SDK_CONTRACT_FILES = {
    "contract_test.go",
    "compatibility_test.go",
    "testdata/csv-session.json",
    "testdata/compatibility.json",
}


def inventory(root):
    sdk = root / "pkg/godeplugin"
    sources = sorted(sdk.rglob("*.go"))
    testdata = sdk / "testdata"
    if testdata.is_dir():
        sources += sorted(testdata.rglob("*.json"))
    out = {}
    for p in sources:
        rel = p.relative_to(sdk).as_posix()
        if rel in HOST_ONLY_SDK_FILES:
            continue
        out[rel] = hashlib.sha256(p.read_bytes()).hexdigest()
    missing = sorted(REQUIRED_SDK_CONTRACT_FILES - set(out))
    if missing:
        sys.exit(f"{root} missing required SDK contract files: {', '.join(missing)}")
    return out


def run(args, cwd=HOST, env=None):
    subprocess.run(args, cwd=cwd, env=env, check=True, timeout=600)


def command(host, action, directory, options):
    completed = subprocess.run([host, "plugin", action, directory, "--json", *options],
                               capture_output=True, text=True, timeout=155)
    if completed.returncode:
        raise RuntimeError(f"{directory.name}: {action} failed ({completed.returncode})")
    return json.loads(completed.stdout)


def verify_archives(folder, plugins, platform):
    """Apply the marketplace's archive checks to every target, offline."""
    scripts = plugins / "scripts"
    sys.path.insert(0, str(scripts))
    try:
        check = runpy.run_path(str(scripts / "validate-pr.py"))
    finally:
        sys.path.pop(0)
    index = json.loads((folder / "index.json").read_text(encoding="utf-8"))
    entry = index["plugins"][0]
    version = entry["versions"][0]
    if not version.get("capabilityProfile") or len(version["artifacts"]) != 5:
        sys.exit("missing capability profile or platform")
    outputs = {}
    for target, artifact in version["artifacts"].items():
        pkg = folder / artifact["url"].rsplit("/", 1)[1]
        data = pkg.read_bytes()
        if hashlib.sha256(data).hexdigest() != artifact["sha256"] or len(data) != artifact["size"]:
            sys.exit(f"{target} package checksum or size mismatch")
        manifest = check["inspect_archive_and_read_manifest"](data, artifact["url"], target)
        if (manifest["id"] != entry["id"] or manifest["version"] != version["version"]
                or manifest.get("permissions", []) != version.get("permissions", [])
                or check["plugin_ui"].capability_profile(manifest) != version["capabilityProfile"]):
            sys.exit(f"{target} package differs from registry")
        outputs[target] = pkg
    print("PASS", entry["id"], "archive inventories and profiles", len(outputs), flush=True)
    return outputs[platform]


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("plugins", type=Path)
    parser.add_argument("--gode", type=Path, help="use an already-built local host")
    parser.add_argument("--archives", action="store_true", help="also exercise built archive installation")
    args = parser.parse_args()
    plugins = args.plugins.resolve()
    left, right = inventory(HOST), inventory(plugins)
    different = sorted(k for k in set(left) | set(right) if left.get(k) != right.get(k))
    if different:
        sys.exit("SDK / contract drift: " + ", ".join(different))
    if (HOST / "docs/plugin-extension/csv-session.json").read_bytes() != (HOST / "pkg/godeplugin/testdata/csv-session.json").read_bytes():
        sys.exit("The published transcript and SDK fixture differ")
    print(f"Matched {len(left)} SDK and contract files", flush=True)
    for tree in (HOST, plugins):
        run(["go", "test", "-count=1", "./pkg/godeplugin/..."], tree)
    run([sys.executable, "-B", "scripts/test_capabilities.py"], plugins)
    run([sys.executable, "-B", "scripts/test_plugin_ui.py"], plugins)
    with tempfile.TemporaryDirectory(prefix="gode-compat-") as td:
        tmp = Path(td)
        host = args.gode.resolve() if args.gode else tmp / ("gode.exe" if os.name == "nt" else "gode")
        env = dict(os.environ, CGO_ENABLED="0")
        if not args.gode:
            run(["go", "build", "-buildvcs=false", "-trimpath", "-o", host, "."], env=env)
        identity = hashlib.sha256(host.read_bytes()).hexdigest()
        examples = [HOST / "examples/plugins/properties", plugins / "plugins/gode.spreadsheet",
                    plugins / "plugins/gode.canvas"]
        for key in ("GODE_TEST_GRID_PREVIOUS", "GODE_TEST_PROPERTIES_PREVIOUS", "GODE_TEST_CANVAS_PREVIOUS"):
            env.pop(key, None)
        for source in examples:
            dest = tmp / source.name
            run([sys.executable, "-B", plugins / "scripts/build-dev.py", source, "--output", dest], plugins)
            env["GODE_TEST_" + source.name.split(".")[-1].upper() + "_DEV"] = str(dest)
            before = inventory_files(dest)
            for flags in ([], ["--native"]) if source.name == "gode.canvas" else ([],):
                info = command(host, "validate", dest, flags)
                if not info["compatible"] or info["protocol"] != 1 or info["isolation"]["osSandbox"]:
                    sys.exit("unexpected compatibility result")
                # Only approve the exact temporary build of the repository's
                # own examples. Never do this for an arbitrary downloaded file.
                replay = command(host, "test", dest, [*flags, "--approve", info["sha256"]])
                if replay["sha256"] != info["sha256"] or not replay["cases"]:
                    sys.exit("digest or replay case list mismatch")
                for case in replay["cases"]:
                    required = {"timeout", "duplicate", "external-change", "write-failure",
                                "backup", "process-exit", "lost-save-ack", "recover"}
                    if "panel" in case["checks"]:
                        required = {"panel", "view", "close"}
                    if not required.issubset(case["checks"]):
                        sys.exit("incomplete fault coverage")
                print("PASS", info["id"], info["providers"][0]["renderer"], len(replay["cases"]), flush=True)
            if before != inventory_files(dest):
                sys.exit("sample directory modified during replay")
        if args.archives:
            platform = subprocess.check_output(["go", "env", "GOHOSTOS", "GOHOSTARCH"], text=True, cwd=HOST)
            for name in ("spreadsheet", "canvas"):
                run(["bash", "scripts/package-plugin.sh", "plugins/gode." + name, tmp / name], plugins)
                pkg = verify_archives(tmp / name, plugins, "-".join(platform.split()))
                env["GODE_TEST_GRID_PLUGIN" if name == "spreadsheet" else "GODE_TEST_CANVAS_PLUGIN"] = str(pkg)
            env["GODE_TEST_CANVAS_SAMPLE"] = str(plugins / "plugins/gode.canvas/sample.drawing")
            env["GODE_TEST_PROPERTIES_ZIP"] = str(tmp / "form.zip")
            run(["bash", "scripts/package-properties-plugin.sh", tmp / "form.zip"], env=env)
            run(["go", "test", "-count=1", "-run",
                 "^Test(CanvasArchive|PropertiesPluginArchive|SpreadsheetArchive|Dev|PlatformDistribution|"
                 "MarketplaceCapability|MarketplaceUpgrade|MarketplaceLegacy|DirectUpgrade|ReloadNeeds|PluginCLI|PluginValidate|"
                 "InstalledGeneration|InstalledRecords|InstallationLease|InstallationRefuses|EditorCannotWrite|DirtyEditorAlias|FileEditorWebDraft)",
                 "./internal/plugins", "./internal/pluginweb", "./internal/cli", "./internal/ui"], env=env)
        if hashlib.sha256(host.read_bytes()).hexdigest() != identity:
            sys.exit("host changed during replay")
        print("Host SHA-256", identity)


def inventory_files(folder):
    return {p.relative_to(folder): hashlib.sha256(p.read_bytes()).hexdigest()
            for p in folder.rglob("*") if p.is_file()}


if __name__ == "__main__":
    main()
