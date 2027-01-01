---
name: research
description: Start, check or cancel in-depth research with the attache research command. Use it when someone asks for deep or thorough research, or asks to be told the result later. Not for questions that a few searches can answer now.
---

# Research

Research runs on its own in a separate conversation and may take many minutes. The person is notified with a link to the result.

```sh
attache research start --title "Heat pumps" - <<'EOF'
Complete instructions.
EOF
```

- The research cannot see this conversation. Include every relevant detail, limit and preference from it.
- The title is short, because the notification shows it.
- Read the output, which says whether it started and who will be notified. Tell the person briefly, and do not do the work yourself.
- Only one research task runs at a time.

## Checking and cancelling

- `attache research check` lists recent tasks. `attache research check ID` also shows the result of a finished one.
- `attache research cancel` stops the newest task that is still running, and `attache research cancel ID` a particular one. Do this only when someone asks.

## In a scheduled script

A scheduled job belongs to no conversation, so add `--for NAME` to each command, or `--for household` for everyone. `start` exits with an error if the research could not start, for example because another task is still running.
