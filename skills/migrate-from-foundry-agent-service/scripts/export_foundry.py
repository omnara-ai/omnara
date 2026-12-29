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
import re
import sys
from functools import cache
from urllib.parse import urlsplit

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


def tools(resources, kind):
    for resource in resources:
        for tool in resource.get("tools") or []:
            if tool["type"] == kind:
                yield tool


def toolbox_versions():
    base = urlsplit(endpoint)
    prefix = base.path.rstrip("/") + "/toolboxes/"
    refs = set()
    for tool in tools(definitions, "mcp"):
        url = urlsplit(tool.get("server_url") or "")
        if (url.scheme, url.netloc.lower()) != (base.scheme, base.netloc.lower()) or not url.path.startswith(prefix):
            continue
        match = re.fullmatch(r"([\w-]+)(?:/versions/([\w-]+))?/mcp/?", url.path[len(prefix):])
        if not match:
            raise ValueError(f"Unsupported project toolbox path: {url.path}")
        refs.add(match.groups(default=""))

    selected = {}
    for name, version in sorted(refs):
        try:
            if not version:
                version = project.toolboxes.get(name).default_version
            elif version == "latest":
                version = project.toolboxes.get(name).versions.latest.version
            if (name, version) not in selected:
                selected[name, version] = project.toolboxes.get_version(name, version).as_dict()
        except Exception as error:
            raise RuntimeError(f"Toolbox {name} version {version or 'default'}: {error}") from error
    return list(selected.values())


@cache
def skills_by_id():
    # Shell references use opaque IDs, but download_version takes a skill name.
    return {skill.id: skill for skill in project.skills.list()}


@cache
def get_skill(name):
    return project.skills.get(name)


def resolve_skill(ref):
    version = ref.get("version")
    if "skill_id" in ref:
        skill = skills_by_id().get(ref["skill_id"])
        if not skill:
            raise ValueError(f"Unknown Foundry skill ID: {ref['skill_id']}")
        name = skill.name
    else:
        name = ref["name"]
        skill = None
    if not version or version == "latest":
        skill = skill or get_skill(name)
        version = skill.latest_version if version else skill.default_version
    if not name or not version:
        raise ValueError("Missing skill name or version")
    return name, version


def skill_zip(name, version):
    return b"".join(project.skills.download_version(name, version))


@cache
def file_info(file_id):
    return openai.files.retrieve(file_id).to_dict()


def store_files(store):
    return [file_info(file.id) for file in openai.vector_stores.files.list(store)]


downloaded = {}


def file_content(file_id):
    if file_id in downloaded:
        return downloaded[file_id].read_bytes()
    return openai.files.content(file_id).read()


save("agent.json", lambda: project.agents.get(agent).as_dict())
versions = save("versions.json", lambda: rows(project.agents.list_versions(agent)))
definitions = [v["definition"] for v in versions or []]
toolboxes = save("toolboxes.json", toolbox_versions)
save("deployments.json", lambda: rows(project.deployments.list()))
save("connections.json", lambda: rows(project.connections.list()))  # secrets are masked
save("routines.json", lambda: rows(project.beta.routines.list()))
save("memory_stores.json", lambda: rows(project.beta.memory_stores.list()))

used = definitions + (toolboxes or [])
sources = used + [tool.get("environment") or {} for tool in tools(used, "shell")]
skills = set()
for source in sources:
    for ref in source.get("skills") or []:
        if ref.get("type") == "inline":  # Already embedded in the exported definition.
            continue
        try:
            skills.add(resolve_skill(ref))
        except Exception as error:
            label = f"skill {ref.get('skill_id') or ref.get('name') or '<missing reference>'}"
            failed.append(label)
            print(label, "FAILED:", error)

for name, version in sorted(skills):
    save(f"skills/{name}-{version}.zip", skill_zip, name, version)

stores = {store for tool in tools(used, "file_search") for store in tool.get("vector_store_ids") or []}
for store in sorted(stores):
    files = save(f"knowledge/{store}.json", store_files, store)
    names = set()
    for file in files or []:
        # Keep only the last part of the name, so a stored file can't be written outside the folder.
        filename = pathlib.PurePath(file["filename"]).name
        if filename in names:
            filename = f"{file['id']}-{filename}"
        names.add(filename)
        path = f"knowledge/{store}/{filename}"
        if save(path, file_content, file["id"]) is not None:
            downloaded[file["id"]] = out / path

if failed:
    sys.exit(f"{len(failed)} read(s) failed: {', '.join(failed)}")
