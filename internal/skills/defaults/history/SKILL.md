---
name: history
description: Find and read past conversations with the attache history command. Use it when someone refers to something said, asked, found or done before that is not in this conversation, or asks why you did something.
---

# Past conversations

These cover everyone's conversations with you, from the web chat and voice.

```sh
attache history search heat pump            # by words, best match first
attache history search --from 2026-01-25 --to 2026-01-31 heat pump
attache history search                      # the most recent
attache history read ID
```

1. Search for a few distinctive words that were probably used. Conversations with only some of them are also found. If nothing fits, try other words for the same thing.
2. Dates are whole days, and both are included. The first line of the result says what day it is now.
3. Read the conversation before you answer, because the search shows only one message from it. `ID` can also be the conversation's web address.

- `read --steps` also shows your thinking and tool calls. Use it to explain why you did something, or what went wrong.
- A long conversation comes in parts. The end of each part gives the `--start` number for the next.
- `search --limit 30` shows more results. The default is 10, and the most is 50.
