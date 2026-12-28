# Home Assistant Voice Integration Examples

These generic examples connect Home Assistant Assist satellites to Attaché for both live spoken conversation and background voice delegation. Replace placeholder entity IDs (such as `assist_satellite.kitchen_voice_satellite` and `select.kitchen_voice_satellite_assistant`) and the loopback port (`8085`) to match your deployment.

## 1. Dedicated Home Assistant Voice Token

Generate a random bearer token and provide it to both services:

- In Attaché's environment file, set `ATTACHE_HA_VOICE_TOKEN=<token>`.
- In Home Assistant's `secrets.yaml`, set:

```yaml
attache_voice_auth: "Bearer <token>"
```

Attaché accepts this token only on `/api/v1/voice/*` and `/v1/*` and rejects it on all general web and `/api/v1/*` routes.

## 2. Second `local_openai` Config Entry (Live Spoken Conversation)

Create a second `local_openai` (v1.18.0+) integration entry in Home Assistant:

- Server type: `Generic OpenAI-Compatible`
- Entry title: `Attaché`
- Base URL: `http://127.0.0.1:8085/v1`
- API key: the same `<token>` value stored in `ATTACHE_HA_VOICE_TOKEN`
- Custom headers: `X-HA-Conversation-Id: {{ conversation_id }}`

Do not set a static `X-Attache-Speaker` header on a shared household satellite entry. A single-person bedroom satellite or future speaker-ID sensor can populate `X-Attache-Speaker` without changing Attaché.

Add a Conversation subentry named `Atty`:

- Model: `attache`
- `max_message_history`: `0` (Attaché reads only the newest user utterance and manages full history inside `pi`)
- `strip_emojis`: `true`
- `always_continue_conversation`: `false`
- LLM tool APIs: none selected (`pi` provides all tools)
- System prompt: minimal placeholder (ignored by Attaché)
- Context injection method: `System`
- Context injection template:

```jinja
satellite_id={{ device_entities(device.id) | select('match', '^assist_satellite\\.') | first | default('') if device else '' }}
home_slot_entity={{ device_entities(device.id) | select('match', '^select\\..*_assistant$') | first | default('') if device else '' }}
home_slot_state={{ states(device_entities(device.id) | select('match', '^select\\..*_assistant$') | first | default('')) if device else '' }}
area={{ area.name if area else '' }}
```

## 3. Assist Pipeline (`Attaché Pipeline`)

Create an Assist pipeline named `Attaché Pipeline` alongside your preferred home-control pipeline:

- Speech-to-text: match your primary pipeline (for example `stt.onnx_asr`)
- Conversation agent: the `Attaché` `Atty` conversation entity
- Text-to-speech: match your primary pipeline (for example `tts.openai_streaming`)
- Prefer handling commands locally: `false` (ensures every spoken turn reaches Atty directly instead of being intercepted by local intents)

## 4. Per-Satellite Slot Settings

Configure both assistant slots on each dual-wake-word satellite:

- Home Slot (slot 1):
  - Wake word: your house wake word
  - Assistant pipeline: `preferred`
  - Follow-up time: `6` seconds
  - Follow-ups in a row: `10`
  - Reply delivery: `Early`
  - Max thinking time: `90` seconds
- Attaché Slot (slot 2):
  - Wake word: a distinct wake word (for example `Hey Jarvis`)
  - Assistant pipeline: `Attaché Pipeline`
  - Follow-up time: `6` seconds
  - Follow-ups in a row: `10`
  - Reply delivery: `Early`
  - Max thinking time: `90` seconds

## 5. YAML Files and Exposed Scripts

- `configuration.yaml`: adds five `rest_command` definitions targeting Attaché on loopback.
- `scripts.yaml`: defines five `mode: parallel` scripts (`talk_to_atty`, `ask_agent`, `check_task`, `set_agent_model`, `agent_status`). Expose all five scripts to Assist so your House Voice Agent can call them as tools. A sixth, `attache_end_listening`, is for Attaché itself: do not expose it, and list the follow-up time entities of each satellite in it.
- `automations.yaml`: adds a `mode: parallel` automation that returns any satellite's Home Slot from `Attaché Pipeline` back to `preferred` after 30 seconds of idle time and on Home Assistant startup.
- `house-voice-agent-prompt.md`: prompt rules to append to your House Voice Agent so it handles home control directly, switches slots on request, delegates background tasks cleanly, and asks for confirmation before interrupting a busy shared model.

The two other automations support stopping Atty (section 6). Give them your own entity IDs.

## 6. Stopping Atty

Set `voice.end_listening_script` to `script.attache_end_listening` in Attaché's configuration. These then end an exchange:

- The satellite's action button, at any time, or the stop word while Atty speaks. `attache_stop_from_satellite` calls `POST /api/v1/voice/stop`, which cancels running work without announcing it. It uses the `esphome.techo5_voice` event, so other satellite firmware needs a different trigger.
- A spoken phrase from `voice-stop-phrases.md`, such as "stop" or "never mind". Attaché acts on these itself, without asking the model. Phrases such as "thanks" close the microphone but let running work finish.
- The agent's `end_conversation` tool, for any other wording.

A dropped request from Home Assistant still does not cancel anything, because Attaché cannot tell it from a network failure.

## 7. What the speaker hears while Atty works

Attaché fills silence with short status phrases, such as "I'm searching the web now." They are spoken only: Attaché does not save them in the Conversation or send them to the agent. The satellite's `Reply delivery` must be `Early`.

- `voice.progress_interval` (default `10s`) is the longest silence while a reply is open. The first phrase comes after 4 seconds, or 1 second after a tool starts.
- After `voice.live_spill_timeout` the reply closes with "I'll tell you when it's done". Phrases then continue as announcements every `voice.announced_progress_interval` (default `30s`), but only while the satellite is idle. Attaché needs permission to read `GET /api/states/<satellite>` for this. Without it, there are no phrases after the reply closes.
- The phrases are in `progress-phrases.md`, by tool, and the web page shows them too. Give each at least five words, because some speech servers hold shorter ones back. An empty file turns them off.
- With `models.title_model` set, that model also names topics: "I'm still thinking about ferry times." and "I found results about ...". It is sent the last 1,500 characters of thinking at most every 8 seconds, or the titles a search returned. A topic that looks wrong is dropped for the ordinary phrase. The instructions are in `progress-thinking-topic.md` and `progress-search-topic.md`.

Home Assistant keeps the phrases in its own chat log for the satellite, where another conversation agent on the same satellite may see them.
