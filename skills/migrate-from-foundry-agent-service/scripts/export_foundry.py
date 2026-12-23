# /// script
# requires-python = ">=3.10"
# dependencies = ["azure-ai-projects>=2.12", "azure-identity"]
# ///
"""Export a Microsoft Foundry agent and everything it uses. Only reads from Foundry.

Usage: uv run export_foundry.py <project-endpoint> <agent-name> <output-folder>

Signs in with the Azure CLI (`az login`). Each file is reported as saved or FAILED: a failed read
doesn't mean that the resource doesn't exist.
"""

import json
import pathlib
import sys

from azure.ai.projects import AIProjectClient
from azure.identity import AzureCliCredential

if len(sys.argv) != 4:
    sys.exit(__doc__)
endpoint, agent, out = sys.argv[1], sys.argv[2], pathlib.Path(sys.argv[3])
project = AIProjectClient(endpoint=endpoint, credential=AzureCliCredential(), allow_preview=True)
openai = project.get_openai_client()
failed = []


def save(name, read, *args):
    """Write what `read(*args)` returns to a file and return it, or report the failure and return None."""
    path = out / name
    path.parent.mkdir(parents=True, exist_ok=True)
    try:
        data = read(*args)
        path.write_bytes(data if isinstance(data, bytes) else json.dumps(data, indent=2, default=str).encode())
    except Exception as error:
        failed.append(name)
        print(name, "FAILED:", error)
        return None
    print(name, f"({len(data)})" if isinstance(data, list) else "saved")
    return data


def rows(items):
    return [item.as_dict() for item in items]


def find(node, key):
    """Yield every item of every list stored under `key`, at any depth."""
    if isinstance(node, dict):
        yield from node.get(key) or []
        node = list(node.values())
    if isinstance(node, list):
        for child in node:
            yield from find(child, key)


def toolbox_versions():
    return [version for box in project.toolboxes.list() for version in rows(project.toolboxes.list_versions(box.name))]


def skill_zip(name, version):
    version = version or project.skills.get(name).default_version
    return b"".join(project.skills.download_version(name, version))


def store_files(store):
    return [openai.files.retrieve(file.id).to_dict() for file in openai.vector_stores.files.list(store)]


def file_content(file_id):
    return openai.files.content(file_id).read()


save("agent.json", lambda: project.agents.get(agent).as_dict())
versions = save("versions.json", lambda: rows(project.agents.list_versions(agent)))
toolboxes = save("toolboxes.json", toolbox_versions)
save("deployments.json", lambda: rows(project.deployments.list()))
save("connections.json", lambda: rows(project.connections.list()))  # secrets are masked
save("routines.json", lambda: rows(project.beta.routines.list()))
save("memory_stores.json", lambda: rows(project.beta.memory_stores.list()))

used = [versions, toolboxes]
for name, version in sorted({(skill["name"], skill.get("version") or "") for skill in find(used, "skills")}):
    save(f"skills/{name}-{version or 'default'}.zip", skill_zip, name, version)

for store in sorted(set(find(used, "vector_store_ids"))):
    files = save(f"knowledge/{store}.json", store_files, store)
    names = set()
    for file in files or []:
        # Keep only the last part of the name, so a stored file can't be written outside the folder.
        filename = pathlib.PurePath(file["filename"]).name
        if filename in names:
            filename = f"{file['id']}-{filename}"
        names.add(filename)
        save(f"knowledge/{store}/{filename}", file_content, file["id"])

if failed:
    sys.exit(f"{len(failed)} read(s) failed: {', '.join(failed)}")
