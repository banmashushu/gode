"""Regenerate MyGo's macOS plist override from the portable file associations."""
import argparse
import json
from pathlib import Path


def document_types(associations):
    docs = []
    for association in associations:
        extensions = association["ext"]
        doc = {
            "CFBundleTypeName": association.get("name") or extensions[0].upper() + " file",
            "CFBundleTypeRole": association.get("role") or "Editor",
            "LSHandlerRank": "Default",
            "CFBundleTypeExtensions": extensions,
        }
        if association.get("mimeType"):
            doc["CFBundleTypeMIMETypes"] = [association["mimeType"]]
        docs.append(doc)

    # macOS accepts folder drops on the Dock icon without considering Gode
    # for the default folder opener. Keep this out of Windows/Linux associations.
    docs.append({
        "CFBundleTypeName": "Workspace Folder",
        "CFBundleTypeRole": "Viewer",
        "LSItemContentTypes": ["public.folder"],
        "LSHandlerRank": "None",
    })
    return docs


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--check", action="store_true")
    args = parser.parse_args()
    path = Path(__file__).resolve().parents[1] / "mygo.json"
    manifest = json.loads(path.read_text(encoding="utf-8"))
    types = document_types(manifest.get("fileAssociations", []))
    # MyGo v0.11.1 replaces the entire plist key rather than appending an entry.
    plist = manifest["macos"]["infoPlist"]
    if args.check:
        if plist.get("CFBundleDocumentTypes") != types:
            parser.exit(1, "Run python3 scripts/sync-macos-document-types.py after editing fileAssociations.\n")
    else:
        plist["CFBundleDocumentTypes"] = types
        path.write_text(json.dumps(manifest, ensure_ascii=False, indent=2) + "\n", encoding="utf-8")
