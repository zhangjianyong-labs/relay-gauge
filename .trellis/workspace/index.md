# Workspace Index

Per-developer journals live under `.trellis/workspace/<name>/`.

## Local developer records

The active developer is set in the ignored `.trellis/.developer` file. Run
`python3 -B .trellis/scripts/get_context.py` locally to find the active journal.
Each developer's local `index.md` lists their sessions and journal
files. Keep names and session records out of this shared index.

## Getting Started

```bash
python3 ./.trellis/scripts/init_developer.py <your-name>
```

Record a session:

```bash
python3 ./.trellis/scripts/add_session.py --title "Short title" --commit - --summary "..."
```

Journals rotate at 2000 lines (`journal-N.md`).
