---
name: change-design
description: Change a decision, table, operation, right or limit in docs/design without leaving contradictions in the other files. Use for any edit to docs/design or docs/proposal.md that changes meaning, not for typos.
---

# Change the design

1. **Find the owner.** `docs/design/README.md` says which file decides the subject. Read that file whole.
2. **Find every other place** with `grep -rn` over `docs/design` and the two proposals, for each name that you change. Usual places:
   - a column or table: `schema.sql`, the copy in the design file, the rules for `tal verify` in `quality.md`
   - an operation: its one row in an operations table, the examples, `internal.proto`
   - a right, token or limit: `access.md`, `checks.md`, `quality.md`
   - a new table: the list under "For a new table" in `storage.md`; a missed item can lose data or leave data after a purge
   - an MCP tool: "The MCP tools of the whole server" in `reading.md`
   - a rule of the format: `format.md` and `format-vectors.json`, as "Golden vectors" in `quality.md` says. Compute the vectors again with an independent program. Never edit a vector to make a test pass. After step 3 no id may change
   - anything that a reader of the proposal was told: `docs/proposal.md`. It also exists as a Claude doc: update that in the same turn, or tell the user that it is stale
3. **Edit** all of them in one go. Leave `docs/research/` as it is.
4. **Check:** `python3 .claude/skills/change-design/scripts/check.py`. Fix until it ends with `faults: 0`. It does not read prose, so it cannot replace step 2.
5. **Try it** if the change is a rule or SQL: `docs/design/schema-test/run.sh`, on SQLite and PostgreSQL. Add a case there for a new table or rule. For anything else, use a small throwaway program and keep it out of the repository.
6. **Review with fresh eyes** if the change touches rights, ids, the schema or what a crash leaves behind. Start two read-only sub-agents and give them the diff, not your conclusion:
   - one attacks: gain a right, lose a record, lose data, by a concrete sequence of calls
   - one compares: contradictions with the other files, and what an engineer could not build without asking
7. **Verify each finding yourself**, fix the real ones, and repeat step 4.
8. **Record it** in the section on what was checked and what was not, at the end of the file. Name what did not run. Then do step 4 again.
9. Commit on a branch and open a pull request. Do not merge it unless a person asks.
