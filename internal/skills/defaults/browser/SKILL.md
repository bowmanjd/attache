---
name: browser
description: Use a real web browser with the attache browser command, where people can already be signed in. Use it for pages that need a click, a form, a sign-in or JavaScript, or when someone asks for the browser. Not for pages that a plain web fetch can read.
---

# Browser

```sh
attache browser open https://example.org && attache browser snapshot
attache browser type e5 'heat pumps' --submit && attache browser wait 'Results' && attache browser snapshot
```

1. A snapshot shows the page as text. Each link, button and field has a reference, such as `e5`.
2. Act on a reference: `click e5`, `type e5 'TEXT'` (`--clear` empties the field first, `--submit` presses Enter), or `select e7 'VALUE'`.
3. Take another snapshot to see what happened. References change with the page, so use only those from the newest snapshot.

Chain commands with `&&`, as above, to save time. Put text in single quotes, so the shell leaves `$` alone.

- `press Escape`, `scroll down 800`, `back`, `wait 'TEXT' --timeout 20s`
- `snapshot --all | grep -i -A 3 price` searches a long page. Otherwise a long page comes in parts, and the end of each part gives the `--start` number for the next.
- `screenshot` saves a picture, for anything the snapshot does not describe, and prints the file's path. Look at it with the `read` tool.
- `open --new-tab URL`, `tabs`, `tab ID`, `close`. Other commands act on the current tab, or on the one given with `--tab ID`.

`attache browser help` lists everything.

## When a person is needed

Never ask for a password, and never guess one. For a sign-in, a CAPTCHA or a payment, ask the person to take over:

```sh
attache browser ask-person 'Please sign in to the library'
```

Then say briefly what you need and end your turn. You will be told when they hand the browser back. While a person is using the browser, every command fails and says so.

## In a scheduled script

A scheduled job belongs to no conversation, so add `--for NAME` to each command to say whose browser to use, or `--for household` for the shared one. Use a person's browser only for a job that person asked for. Scripts cannot ask for help, so have the script notify the person if it meets a sign-in page.

Every command exits with an error if it fails, so start the script with `set -e`. References can differ from run to run, so find them in the snapshot:

```sh
ref=$(attache browser snapshot --for household --all | grep -m1 'button "Search"' | grep -o 'e[0-9]\+')
```

Scripts that run at the same time share a current tab. To keep them apart, open a tab with `--new-tab` and give its ID to the other commands with `--tab`.
