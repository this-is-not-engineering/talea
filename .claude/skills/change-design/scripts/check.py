#!/usr/bin/env python3
"""Mechanical checks over docs/design. Exit code 1 if there is a fault. Needs only the standard library.

Not checked: prose, link anchors, format vectors against format.md, internal.proto, PostgreSQL."""
import collections, json, pathlib, re, sqlite3, sys

ROOT = pathlib.Path(__file__).resolve().parents[4]
D = ROOT / "docs/design"
docs = {p.name: p.read_text() for p in sorted(D.glob("*.md"))}
schema = (D / "schema.sql").read_text()
CODES = set("not_found denied conflict checks_missing behind too_large invalid rate_limited unavailable".split())
faults = 0


def fault(*what):
    global faults
    faults += 1
    print("FAULT", *what)


def statements(sql):
    found = re.finditer(r"^CREATE (?:TABLE (\w+) .*?\n\)[^\n]*;|(?:UNIQUE )?INDEX (\w+).*?;[ ]*(?=\n|--)|VIEW (\w+).*?;\n)", sql, re.M | re.S)
    return {m[1] or m[2] or m[3]: " ".join(re.sub(r"--[^\n]*", "", m[0]).split()) for m in found}


def blocks(text, lang):
    return re.findall(rf"```{lang}\n(.*?)```", text, re.S)


# The schema loads on SQLite, and each copy of a statement equals it.
db = sqlite3.connect(":memory:")
try:
    lite = re.sub(r"/\*sqlite (.*?)\*/", r"\1", schema).replace("BYTEA", "BLOB").replace("BIGINT", "INTEGER")
    db.executescript(lite)
    tables = {t for (t,) in db.execute("SELECT name FROM sqlite_master WHERE type = 'table'")}
    for table in tables:
        for key in db.execute(f"PRAGMA foreign_key_list({table})"):
            if key[2] not in tables:
                fault("schema.sql", table, "has a foreign key to a missing table", key[2])
except sqlite3.Error as e:
    fault("schema.sql does not load:", e)
final = statements(schema)
for name, text in docs.items():
    if name == "checkout.md":  # the database of the client
        continue
    for block in blocks(text, "sql"):
        code = re.sub(r"--[^\n]*", "", block)
        if len(re.findall(r"\bCREATE\s+(?:UNIQUE\s+)?(?:TABLE|INDEX|VIEW)\b", code, re.I)) != len(statements(block)):
            fault(name, "has a CREATE in a form that this check cannot compare:", code.strip()[:60])
        for table, sql in statements(block).items():
            if (name, table) == ("fallback.md", "git_packs"):  # exists in the fallback only
                continue
            if final.get(table) != sql:
                fault(name, table, "differs from schema.sql" if table in final else "is not in schema.sql")

# The rules for `tal verify` still fit the schema.
rules = [s for b in blocks(docs["quality.md"], "sql") for s in re.sub(r"--[^\n]*", "", b).split(";") if s.strip()]
for rule in rules:
    try:
        db.execute("EXPLAIN " + rule)
    except sqlite3.Error as e:
        fault("quality.md rule:", e, "|", " ".join(rule.split())[:70])

# Each operation has one row, and its errors are known codes.
rows = collections.defaultdict(list)
for name, text in docs.items():
    lines, head = text.split("\n"), None
    for i, line in enumerate(lines):
        if not line.startswith("|"):
            head = None
            continue
        cells = [c.strip() for c in re.split(r"(?<!\\)\|", line.strip().strip("|"))]
        if i + 1 < len(lines) and re.match(r"^\|[-:| ]+\|$", lines[i + 1]):
            head = cells
        elif head and head[0] in ("Operation", "Name", "Call") and {"Input", "Output"} <= set(head):
            row = dict(zip(head, cells))
            if not cells[1].startswith("see `"):
                for op in re.findall(r"`([a-z_]+)`", cells[0]):
                    rows[op].append(f"{name}:{i + 1}")
            for code in re.findall(r"`([a-z_]+)`", re.sub(r"\([^)]*\)|use `from`", "", row.get("Errors", ""))):
                if code not in CODES:
                    fault(f"{name}:{i + 1}", "unknown error code", code)
for op, where in rows.items():
    if len(where) > 1:
        fault("operation", op, "has several rows:", *where)

# Links lead somewhere, JSON parses, no dashes.
for path in [ROOT / "README.md", ROOT / "CLAUDE.md", *ROOT.glob("docs/*.md"), ROOT / "docs/research/README.md", *D.glob("*.md")]:
    for target in re.findall(r"\]\(([^)#\s]+)[^)]*\)", path.read_text()):
        if not re.match(r"https?:|mailto:", target) and not (path.parent / target).exists():
            fault(path.relative_to(ROOT), "broken link", target)
for name, text in docs.items():
    for block in blocks(text, "json"):
        try:
            json.loads(block)
        except ValueError:
            try:
                [json.loads(line) for line in block.strip().split("\n")]  # one value for each line
            except ValueError as e:
                fault(name, "JSON:", e, block[:40].replace("\n", " "))
json.loads((D / "format-vectors.json").read_text())
for path in D.iterdir():
    for i, line in enumerate(path.read_text().split("\n"), 1) if path.is_file() else ():
        if "\u2013" in line or "\u2014" in line:
            fault(f"{path.name}:{i}", "has a dash")

print(f"{len(docs)} files, {len(final)} schema statements, {len(rules)} verify rules, {len(rows)} operations")
print("faults:", faults)
sys.exit(faults > 0)
