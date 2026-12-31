---
name: wizard
description: Generate an interactive bash wizard that walks a human through steps only they can perform. Use when provisioning infrastructure, setting up credentials or CI secrets, walking an unfamiliar third-party dashboard, or running a one-off migration or cutover. Don't invoke this for steps the agent can perform itself.
---

# Wizard

Generate only the requested procedure. Keep private values out of the workspace. Use synthetic placeholders and an explicitly selected private destination outside the repository. Remote writes, system changes and commits each require corresponding authorization.

Use [template.sh](template.sh) for interactive stages, hidden input, confirmations and a summary. Keep the script in a private temporary directory by default. An authorized, reusable version may contain only public instructions and placeholders.

The template has no local credential store. Keep input in memory by default. A CI-only secret goes directly to its authorized destination through standard input, with no local copy or fallback file even if the upload fails. Local persistence requires a separate request with an explicit private path outside every repository. Only then add a destination-specific writer. Verify the resolved path and private ownership, reject symlinks and unsafe permissions, and restrict new files to the owner. If the destination is unclear, leave that write pending.

## Process

### 1. Scope the procedure

Work out every manual step the human must take and every value that gets captured along the way. Read the repo first, don't ask cold:

- For setup, inspect public templates, documentation and variable names in workflow definitions. Include only the inputs needed for the requested procedure.
- For a migration or transition: the current state, the target state, and the irreversible actions between them.

Then show the user the ordered list of stages and the values each produces, and confirm: they may add, drop, or reorder.

**Done when:** every stage is named in order, and for each captured value you know (a) where the human gets it, (b) its authorized destination, if any, and (c) whether it's secret (hidden entry) or public.

### 2. Map each stage's journey

For each stage, write the precise path a human follows: which URL to open, what to do there, where a value is shown, which variable it fills: e.g. "Dashboard → Developers → API keys → Reveal test key → copy". Where you don't actually know the current UI or the exact command, say so and ask the user or check the docs: never invent steps that may not exist.

**Done when:** every stage traces to concrete instructions a stranger could follow.

### 3. Author the wizard

Adapt the template for the requested steps. Replace the example with one `stage` per action in dependency order, set `TOTAL_STAGES` and remove unused helpers. Use `ask_secret` for hidden input. Keep secrets out of logs, command arguments and summaries. Confirm the target and authorization before any remote or irreversible action. Use `set_secret` only for approved CI secrets, and `set_var` only for public values. Clear temporary inputs after use.

### 4. Verify and hand off

- `bash -n <script>`; run `shellcheck` if available.
- `chmod +x <script>`.
- Don't run it end-to-end yourself: it opens browsers and blocks on human input. Trace it statically instead: every value from step 1 is captured and lands where step 1 said, and every `set_secret` name exactly matches a `secrets.*` reference in CI.
- Tell the user how to run it. For repeatable setup, link the sanitized procedure from the README within the requested scope.
