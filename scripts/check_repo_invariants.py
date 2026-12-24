"""Offline repository checks. Requires Python's standard library and Git."""

from pathlib import Path
import re
import subprocess
import sys
from urllib.parse import unquote, urlsplit


ROOT = Path(__file__).resolve().parents[1]
OPTIONAL_ALIASES = {
    "SIGNAL_STALE_ORDER_SEC", "SIGNAL_MAX_OPEN_POSITIONS",
    "SIGNAL_MAX_DAILY_LOSS_RUB", "SIGNAL_MAX_CONSECUTIVE_LOSSES",
}
ENV_READ = re.compile(
    r'\b(getenv|get|getAlias|os\.Getenv|os\.LookupEnv)\s*\(\s*"([A-Z_][A-Z_0-9]*)"'
    r'(?:\s*,\s*"([A-Z_][A-Z_0-9]*)")?'
)
SECRET = re.compile(rb"\bt\.[\w.-]{80,}|\bBearer[ \t]+[\w.+/=-]{32,}", re.I)


def check_env():
    required = set()
    for path in (ROOT / "internal/config").glob("*.go"):
        if path.name.endswith("_test.go"):
            continue
        code = path.read_text(encoding="utf-8")
        code = re.sub(r"/\*.*?\*/|//[^\n]*", "", code, flags=re.S)
        for getter, key, alias in ENV_READ.findall(code):
            required.add(key)
            if getter == "getAlias" and alias and alias not in OPTIONAL_ALIASES:
                required.add(alias)
    example = (ROOT / ".env.example").read_text(encoding="utf-8")
    documented = set(re.findall(r"^[ \t]*#?[ \t]*([A-Z_][A-Z_0-9]*)\s*=", example, re.M))
    for key in sorted(required - documented):
        yield f".env.example: missing {key}"


def build_coverage(commands, names):
    covered = set()
    for command in commands:
        if not re.match(r"^\s*[@+]*(?:\w+=\S+\s+)*go\s+build\s", command):
            continue
        args = command.split()
        if "./..." in args or "./cmd/..." in args:
            return names
        covered.update(name for name in names if f"./cmd/{name}" in args)
    return covered


def check_builds():
    names = {p.name for p in (ROOT / "cmd").iterdir() if p.is_dir()}
    # Follow prerequisites of the project's simple Make rules without executing them.
    makefile = (ROOT / "Makefile").read_text(encoding="utf-8")
    rules = {}
    for match in re.finditer(r"^([\w-]+):([^\n]*)((?:\n\t[^\n]*)*)", makefile, re.M):
        target, deps, recipe = match.groups()
        rules[target] = (deps.split("#")[0].split(), recipe.splitlines())

    def recipes(target, visited):
        if target in visited:
            return
        visited.add(target)
        deps, commands = rules.get(target, ([], []))
        for dep in deps:
            yield from recipes(dep, visited)
        for command in commands:
            yield command.partition("#")[0]

    built = build_coverage(recipes("build-all", set()), names)
    workflow = (ROOT / ".github/workflows/ci.yml").read_text(encoding="utf-8")
    ci = []
    for line in workflow.splitlines():
        command = line.partition("#")[0].strip()
        command = re.sub(r"^(?:-\s*)?run:\s*", "", command)
        if re.match(r"^make\s+", command):
            for target in command.split()[1:]:
                ci.extend(recipes(target, set()))
        else:
            ci.append(command)
    for source, coverage in [("Makefile build-all", built),
                             (".github/workflows/ci.yml", build_coverage(ci, names))]:
        for name in sorted(names - coverage):
            yield f"{source}: missing build for cmd/{name}"


def check_links():
    # Inline links, images and reference definitions outside Markdown code examples.
    link = re.compile(r'(?:\]\(\s*|^\s{0,3}\[[^]]+\]:\s*)(?:<([^>]+)>|([^\s)]+))')
    for folder in (ROOT, ROOT / "docs"):
        for path in sorted(folder.glob("*.md")):
            fence = None
            for number, line in enumerate(path.read_text(encoding="utf-8").splitlines(), 1):
                marker = re.match(r"^\s*(\x60{3,}|~{3,})", line)
                if marker and not fence:
                    fence = marker[1]
                    continue
                if fence:
                    if marker and marker[1].startswith(fence):
                        fence = None
                    continue
                line = re.sub(r"\x60+[^\x60]*\x60+", "", line)
                for angle, bare in link.findall(line):
                    url = urlsplit(angle or bare)
                    if url.scheme or url.netloc or not url.path or url.path.startswith("/"):
                        continue
                    target = unquote(url.path)
                    if not (path.parent / target).exists():
                        yield f"{path.relative_to(ROOT)}:{number}: missing link target {target}"


def check_git():
    ignored = (ROOT / ".gitignore").read_text(encoding="utf-8").splitlines()
    for pattern, probe in ((".env", ".env"), ("data/", "data/counters.json")):
        if pattern not in ignored and "/" + pattern not in ignored:
            yield f".gitignore: missing {pattern}"
        elif subprocess.run(["git", "check-ignore", "--no-index", "-q", probe], cwd=ROOT).returncode:
            yield f".gitignore: ineffective rule for {pattern}"
    tracked = subprocess.check_output(["git", "ls-files", "-z"], cwd=ROOT)
    for raw in tracked.split(b"\0"):
        if not raw:
            continue
        name = raw.decode("utf-8", errors="surrogateescape")
        path = ROOT / name
        if path.name == ".env" or name.startswith("data/"):
            yield f"{name}: runtime file tracked by Git"
            continue
        if path.is_symlink() or not path.is_file():
            continue
        with path.open("rb") as stream:
            for number, line in enumerate(stream, 1):
                if SECRET.search(line):
                    yield f"{name}:{number}: possible secret (value redacted)"


def main():
    errors = [*check_env(), *check_builds(), *check_links(), *check_git()]
    if errors:
        print("\n".join(errors), file=sys.stderr)
        return 1
    print("Repository invariants OK")
    return 0


if __name__ == "__main__":
    sys.exit(main())
