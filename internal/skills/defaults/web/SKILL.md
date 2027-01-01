---
name: web
description: Search the web with the bash command "attache web search WORDS", and read a page as text with "attache web fetch URL". Use them for anything recent or that you are not sure of. Never add a year that nobody mentioned, because your idea of the current year is out of date. These two commands are all you need for ordinary use, so read this skill only for their options or for use in a script.
---

# Web search and pages

```sh
attache web search 'river otter pups'       # five results, with excerpts
attache web search --limit 10 --deep 'heat pump noise limits Pennsylvania'
attache web fetch https://example.org/otters
attache web fetch --all https://example.org/otters | grep -i -B 2 -A 5 pups
```

- The first line says what day it is. If the results are older than the question needs, search again with the right year.
- Put the words in single quotes, so the shell leaves `$`, `?` and `&` alone.
- `--deep` searches more thoroughly and takes longer. `--limit` goes up to 20.
- A long page comes in parts, and the end of each part gives the `--start` number for the next. `--all` prints everything, for `grep` and scripts.
- Several searches or pages can go in one command, for example with a `for` loop.
- If a page is empty, incomplete or refused, it probably needs JavaScript or a sign-in. Use the browser skill for it.
- For a PDF or another file, use `curl -L -o FILE URL`.

## In a script

`attache web search --json` prints `{"answer": ..., "results": [{"title", "url", "content"}]}`:

```sh
attache web search --json 'otter news' | jq -r '.results[] | .title + " " + .url'
```

Both commands also work in scheduled jobs.
