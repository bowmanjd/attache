# Attaché

Attaché is a standalone Go gateway, HTTP and Server-Sent Events API, and server-rendered web chat application that manages `pi --mode rpc` child processes on demand. It gives a small household a single self-hosted place to talk with an AI assistant (Atty) across desktop browsers, installable phone PWAs, the CLI, and Home Assistant voice satellites while keeping secrets out of the agent process.

## Capabilities

- Single-Member and shared `household` Conversations backed by SQLite WAL storage, external-content FTS5 search, cursor pagination, archive and hard-delete flows, on-demand tool-step inspection from `pi` session files, and derived Markdown transcripts.
- Server-rendered Go `html/template` and htmx 4 (`hx-sse`) web interface with server-side Markdown and syntax highlighting, ~10 Hz trailing-block streaming, image attachments, and an offline-aware PWA with Web Push notifications.
- Multi-Member authentication via OpenID Connect (30-day session cookies), scoped Member and bridge API tokens, and a dedicated Home Assistant voice bearer token isolated to voice routes.
- Process-level secret boundary using `attache jail-shell` (`bubblewrap`) and `attache check-path`, plus three embedded TypeScript extensions (`attache-secret-guard`, `attache-models`, `attache-voice`).
- Shared local model router coordination with busy detection, vision capability checks, and explicit confirmation before interrupting a busy model.
- A model menu that marks the loaded model and starts each chat with the thinking level the person last used for it, or one fixed on the Settings page.
- Group chat orchestration with a sender debounce window and an optional small evaluator model that decides when Atty should join.
- Home Assistant voice integration offering both background delegation (`/api/v1/voice/*`) with serialized per-satellite announcements and live spoken conversation (`/v1/models`, `/v1/chat/completions`) with speaker handoff, home-slot return, and spoken or button stops.
- Browser Profile integration for Camofox instances with single-driver locking, an authenticated WebSocket-to-Unix-socket VNC bridge (`/ws/browser/{profile}`), an embedded noVNC panel, and a standalone `/browser` page.

## Quick Start (Local Development)

Build and run Attaché locally on loopback with `--dev-member` (loopback only, requires OIDC to be unconfigured):

```sh
go build ./cmd/attache
./attache serve --dev-member alice
```

Then open `http://127.0.0.1:8085` in a browser. Data is stored in `./attache-state`. To change the address or the data directory, set `listen` or `state_dir` in a JSON configuration file and pass it with `--config /path/to/attache.json`.

## CLI Subcommands

- `attache serve [--config path] [--dev-member name]`: start the gateway and web UI.
- `attache token <create-bridge|list|revoke> [flags]`: manage API tokens directly against the SQLite database.
- `attache show [flags] [conversation]`: print a Conversation with its thinking, tool calls and tool results. See [Reading Conversation History](#reading-conversation-history).
- `attache ask [flags] [prompt]`: send a prompt via the HTTP API (`ATTACHE_URL`, `ATTACHE_TOKEN`) and stream the response.
- `attache conversations [flags]`: list Conversations accessible to the configured API token.
- `attache status [flags]`: show identity and model status from the running gateway.
- `attache model [flags]`: inspect or switch the active model.
- `attache prompts list DIR`: show which prompts DIR overrides, the variables each prompt accepts, and any invalid files (nonzero exit status if there are any).
- `attache prompts export DIR`: write the default prompts into DIR without replacing existing files.
- `attache notify-user NAME "MESSAGE"`: send a message from a script to a person. See [Notifying People from Scripts](#notifying-people-from-scripts).
- `attache history <search|read>` and `attache research <start|check|cancel>`: the commands Atty uses to look up past Conversations and to run long research. See [Skills and Commands](#skills-and-commands).
- `attache browse "TASK"`: how Atty has an isolated worker use the web browser. See [Browser Tasks](#browser-tasks).
- `attache jail-shell` and `attache check-path`: internal sandbox helpers invoked by `attache-secret-guard.ts`.

## Reading Conversation History

The service log holds little besides warnings. To see what Atty did, run `attache show` on the machine that runs Attaché. It reads the database and agent session files directly and changes nothing, so it needs no API token, but it does need read access to the state directory. It can show every Member's Conversations.

```sh
attache show            # list recent Conversations
attache show --last     # show the newest one
attache show conv_123   # show one by ID
```

- `show` and `token` find the state directory through the configuration file named by `ATTACHE_CONFIG`. The NixOS module sets this for the `attache` command it installs. Elsewhere, set it yourself, or pass `--config` or `--state-dir`.
- Besides an ID, `show` accepts the Conversation's web address, a voice task ID, or a Home Assistant conversation ID. With a worker's task ID, such as `task_0123456789abcdef`, it shows what that worker did.
- Messages, thinking and tool calls appear in time order, including those from turns that were stopped or are still running.
- Long tool inputs and results are shortened. `--full` prints them whole, and `--json` prints everything as JSON.
- For voice Conversations, the header lists the Home Assistant conversation IDs, which also appear in Home Assistant's Assist pipeline runs.

## Copying, Exporting and Branching

The ⋮ menu of a message offers these actions besides Delete:

- Copy text copies the message as it reads on the page, and Copy Markdown copies its source.
- Export to file downloads the Markdown source as a `.md` file.
- Branch in new chat starts a Conversation that continues from that message. `POST /api/v1/conversations/{id}/messages/{msg_id}/branch` does the same.

A branch holds copies of everything up to the end of the message's turn, meaning Atty's answer and what Atty did for it. Atty remembers those turns, and the original Conversation does not change. Only the person who branches takes part in the new Conversation, even if the original is shared, and Atty follows that person's instructions there. Deleting a message in one of the two Conversations leaves the copy in the other.

A line below the copied messages links to the original. The chat list marks branches with 🌿 and shows a new branch directly above its original. That only changes the order for the person who branched.

## Deleting Messages

Delete in the ⋮ menu of a message deletes the turn it belongs to, for example after someone pasted a password. A turn is what Atty was sent at one time, plus everything Atty thought, did and answered. A message that Atty has not been sent is deleted alone. The dialog lists the messages before deleting them. `DELETE /api/v1/conversations/{id}/messages/{msg_id}/turn` does the same.

- The owner of a Conversation can delete any turn in it. Others can delete turns that contain a message they wrote. Anyone can delete turns in household Conversations.
- The turn is erased from the database, the agent session file, the transcript and the images on disk, and Atty no longer remembers it. A title made from the turn is replaced.
- Atty must have finished answering first.
- Summaries that Atty made of earlier messages are kept, and so are later messages that repeat something from the turn. To find such copies, paste the secret into the dialog. After deleting, Attaché looks for that exact text in all Conversations, agent session files and transcripts, and in `sandbox.writable_paths`. It lists where the text remains, without storing or repeating it. Images are not searched.
- Attaché cannot remove copies from backups, from notifications already sent, or from other services such as Home Assistant and the model server. Change a leaked secret even after deleting it.

## Shell Commands and Scripts

Atty can write scripts and run them with its `bash` tool. Every command runs inside `bubblewrap`: the filesystem is read-only except for `sandbox.writable_paths`, and files holding credentials are hidden. Commands do have network access. These settings under `sandbox` in the JSON configuration control the rest:

- `env`: variables set for shell commands only, for example `PATH` to choose the available languages, or `TMPDIR` and `HOME` to name a writable directory. Commands can read these values, so do not put secrets here.
- `command_timeout`: the longest any command may run, such as `"15m"`. There is no limit by default.
- `hidden_paths`: more files and directories to hide. Include sockets that would let a script control something outside the sandbox. End a directory with `/` if it may not exist when Attaché starts.
- `proxy_token_file`: lets commands use the credential proxy at `pi.proxy_url`, with the token in this file. Commands never receive `pi.proxy_token_file`, the token Atty's own tools use. Commands can read the token they are given, so allow it only what scripts need. Set the certificate variables your languages use, such as `SSL_CERT_FILE` and `NODE_EXTRA_CA_CERTS`, in `env`.

Keep `/tmp` out of `writable_paths`. Atty's agent process runs outside the sandbox and uses `/tmp`, so a script able to write there might affect it. Use a separate directory.

## Skills and Commands

Atty works mostly through shell commands. A skill is a Markdown file that explains when and how to use one. Atty always knows each skill's name and description, and reads the rest only when a task needs it.

The default skills are in `internal/skills/defaults/`, embedded in the binary. To add your own, set `pi.skills_dir` in the JSON configuration to a directory that contains `NAME/SKILL.md` files. A skill there replaces the default of the same name.

- The `history` skill covers `attache history`, and the `research` skill covers `attache research`. Attaché adds its own command to the end of `PATH` in the sandbox, so both always work.
- Each agent process has its own socket in `runtime/conversations` in the state directory, and `ATTACHE_CONVERSATION_SOCKET` names it. That is how Attaché knows which Conversation runs a command, without giving Atty a token. The sandbox hides the sockets of all other Conversations. If something else runs `attache jail-shell` for a long time, such as a job scheduler, make sure that directory exists before it starts, because a sandbox cannot hide a directory that is created later.
- Scheduled scripts belong to no Conversation. Their commands use the same socket as `notify-user`, and research needs `--for NAME` or `--for household`.

## Browser Tasks

A web page can contain text that is meant to make an AI assistant misuse its tools. So Atty does not open pages in the browser itself. `attache browse 'TASK'` gives the task to a worker, which is a second agent process with its own sandbox, and prints the worker's answer.

- The worker can use `attache browser` and the network, and can write in one directory made for the task. It cannot reach `sandbox.writable_paths`, transcripts, the state directory, past Conversations, scheduled jobs, notifications, or the credential proxy. It has only the built-in tools, without skills, extensions or sign-ins of a Member.
- Set `sandbox.worker_hidden_paths` to other directories that hold personal data, such as `/home`. Everything else that the service's user can read remains readable.
- The network is not restricted, so the worker can reach other machines in your network, and sites where people are signed in. Its answer also still reaches Atty, so a page can influence what Atty is told. The worker limits what a page can do directly, not what it can claim.
- Each task has a directory in `sandbox.worker_tasks_dir` (default `runtime/worker-tasks` in the state directory), which must be readable for Atty. Attaché does not delete these directories, so let something like `systemd-tmpfiles` remove old ones.
- `--task-id ID` continues a task of the same Conversation, with its files and tabs. Atty uses this after a person has signed in to a site for the worker.
- The worker uses the Conversation's model and thinking level, or the default model if the Conversation uses one from a Member's own extension. One worker runs at a time in each Conversation, for at most 30 minutes, and stopping Atty stops it.
- What the worker did is kept in `worker-sessions` in the state directory, for `attache show`. Deleting the Conversation, or the turn that started the worker, deletes that too.
- Scheduled scripts use `attache browser` directly, with `--for NAME`, because no model follows what the page says.

## Notifying People from Scripts

`attache notify-user alice "Take out the trash"` sends a message to a person, or to everyone when the name is `household`. The message is saved in that person's Reminders Conversation. When they reply there, Atty sees what the message said.

- There are three channels: `app` is Attaché's own notifications, `home-assistant` is the Home Assistant app (see [Long Research](#long-research) for its setup), and `voice` speaks the message on a voice satellite.
- Each person chooses their channels on the settings page. A script can also save the choice with `--set app,home-assistant alice` and show it with `--settings alice`. Until someone chooses, both phone apps are used.
- `--via` picks the channels for one message, and `--also` adds channels to the person's own, as in `--also voice`. `--satellite assist_satellite.kitchen` speaks one message on that satellite only.
- The result names the devices whose push service accepted the message. A device can still hide it, for example when its settings block notifications. Refusals are named too, and logged with the reason.
- If the chosen channels all fail, the other phone app is tried. If nobody can be reached, the command says so and exits with status 1, but the message is still saved.
- A satellite that is in use is given two minutes to finish before the message is spoken. Everyone nearby hears it, so it is never used unless someone chooses it.
- Home Assistant's phone notifications pass through outside servers. Unlike the note about finished research, these contain the message.
- The command talks to `runtime/notify.sock` in the state directory, which only the service's own user can open. Set `ATTACHE_NOTIFY_SOCKET` in `sandbox.env` if the command does not know the state directory. It waits up to a minute for Attaché to restart.

## Customizing Prompts

The default prompts are the Markdown files in `internal/prompts/defaults/`, embedded in the binary. To change them, set `prompts_dir` in the JSON configuration and put files with the same names in that directory. A prompt without a file there uses its default.

- Attaché reads the files each time it needs a prompt, so edits need no restart. The `*-system` prompts are the exception for a running agent process: that process keeps the text it started with until it exits after the idle timeout.
- Files are Go `text/template` templates. `attache prompts list DIR` shows the variables each one accepts, such as `{{.DriverName}}`. The `*-system` prompts accept `{{.MemberName}}` in a one-person Conversation, `{{.MemberList}}` in a shared one, and `{{.SatelliteID}}` in one that began on a voice satellite. Each is empty when it does not apply.
- An invalid file is logged and its default used instead.
- An empty file turns off `voice-live-system`, `voice-delegation-system`, `voice-to-web-notice`, or `web-system`. Every other prompt needs text.

Attaché also puts the date above each message it passes to Atty, because `pi` does not say what day it is. People do not see that line in the chat.

## Model Names and Menu

Each model in `models.catalog` has an `alias`, which commands and the database use, and a `display_name`, which should be the model's real name. An optional `label`, such as "General Use", becomes the first line in the model menu, with the display name below it. The menu follows the order of the catalog, and `"hidden": true` leaves a model out.

- Each person can show, hide, rename and reorder models on the settings page. Attaché saves only what differs from the configuration, so later changes to the catalog still reach everyone.
- To rename a model, change its `alias` and add the old one to `former_aliases`. At startup, Attaché moves saved choices to the new alias. The old name still works in commands.
- With `models.smart_proxy_url` set, the menu starts with Auto, which uses whichever Shared Model is loaded. `models.shared_model_id` is the model name that the proxy points at the loaded model (default `smart`).

## Thinking Levels

Every model in `models.catalog` offers the same levels: Off, Low, Medium, High and Extra high. Attaché does not record which ones a model really has. If some of your models lack a level, let the model server or a proxy in front of it choose the closest one.

By default, the agent sends the level as `reasoning_effort`. Some servers need it in another form, which you set once for each provider with `compat`. The keys are those of `compat` in `pi`'s model configuration. This form works with llama.cpp, including for models that can only turn thinking on or off:

```json
{
  "models": {
    "providers": [
      {
        "id": "local",
        "base_url": "http://127.0.0.1:8080/v1",
        "compat": {
          "supportsDeveloperRole": false,
          "thinkingFormat": "chat-template",
          "chatTemplateKwargs": {
            "enable_thinking": {"$var": "thinking.enabled"},
            "reasoning_effort": {"$var": "thinking.effort"}
          }
        }
      }
    ]
  }
}
```

## Long Research

Ask Atty, in the web chat or by voice, to research something in depth or to tell you later. Atty runs `attache research start`, which starts a separate Conversation for the work, so the current one stays free. When the research ends, its people are notified with a link to the answer.

- Notifications go to every device on which a person turned them on in Attaché's settings, unless the person chose only the Home Assistant app there.
- They can also go through the Home Assistant app. Add `"home_assistant_notify": "notify.mobile_app_<phone>"` to the person's entry in the members file. Home Assistant names this action after the phone, so two phones with the same name share one action and only one of them receives the message. Give each phone its own name in the app first. The message leaves out the answer, because it passes through outside servers.
- A scheduled script can start research too, with `--for NAME`.
- To cancel, ask Atty in any Conversation, or open the research and press stop. A voice satellite's stop button and stop phrases do not affect it.
- One research task runs at a time, which leaves a local model free to answer other people.
- If Attaché restarts, unfinished research continues, up to twice.

## Asking About Past Conversations

Ask Atty about something from an earlier conversation, in the web chat or by voice, such as "What did you find out about heat pumps last week?" or "Why did you turn off the lights yesterday?" Atty has two commands for this:

- `attache history search` finds Conversations by words, dates, or both. It searches titles and messages, but not thinking or tool calls. Conversations with more of the words, and rarer ones, come first.
- `attache history read` reads one of them, with the thinking and tool calls if asked.

Both cover every Member's Conversations, including archived ones, no matter who is asking. Dates and times use the time zone of the machine that runs Attaché.

## NixOS Module

The repository flake exports `packages.<system>.default`, `devShells.<system>.default`, and `nixosModules.default` (`services.attache`):

- `services.attache.enable`: enable the hardened `attache.service` systemd unit, and install an `attache` command that uses the service's configuration.
- `services.attache.settings`: JSON configuration written to `/nix/store/...-attache.json` and passed to `attache serve --config`.
- `services.attache.environmentFile`: a single path or a list of `EnvironmentFile` paths holding runtime secrets such as `ATTACHE_OIDC_CLIENT_SECRET`, `ATTACHE_HA_VOICE_TOKEN`, and `CAMOFOX_ACCESS_KEY`.
- `services.attache.extraPath`: additional packages placed on `PATH` (for example `pi`, `bubblewrap`, `ripgrep`, `fd`, `duckdb`, `sqlite`).

## Home Assistant Voice Setup

Generic Home Assistant YAML examples (`rest_command`, exposed `mode: parallel` scripts, 30-second idle return automation, and `local_openai` pipeline settings) live under `docs/home-assistant-examples/`.

## Development Verification

Run all four checks before committing changes:

```sh
gofmt -l .
go vet ./...
go test -race ./...
nix build
```
