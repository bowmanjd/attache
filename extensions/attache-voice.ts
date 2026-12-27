import type { ExtensionAPI } from "@earendil-works/pi-coding-agent";
import { Type } from "typebox";

function internalBaseURL(): string {
	return (process.env.ATTACHE_INTERNAL_URL ?? "").trim().replace(/\/+$/, "");
}

function agentToken(): string {
	return (process.env.ATTACHE_AGENT_TOKEN ?? "").trim();
}

interface VoiceCallbackResponse {
	switched?: boolean;
	recognized?: boolean;
	member?: string;
	conversation_id?: string;
	known_members?: string[];
	slot?: string;
	entity_id?: string;
	message?: string;
	error?: {
		code?: string;
		message?: string;
	};
}

async function postInternalVoice(
	path: string,
	body: Record<string, unknown>,
	signal: AbortSignal | undefined,
): Promise<{ ok: boolean; status: number; data: VoiceCallbackResponse; raw: string }> {
	const base = internalBaseURL();
	const token = agentToken();
	if (!base || !token) {
		throw new Error("Voice callback environment is not configured.");
	}
	const resp = await fetch(`${base}${path}`, {
		method: "POST",
		headers: {
			"Content-Type": "application/json",
			Accept: "application/json",
			Authorization: `Bearer ${token}`,
		},
		body: JSON.stringify(body),
		signal,
	});
	const raw = await resp.text();
	let data: VoiceCallbackResponse = {};
	try {
		data = JSON.parse(raw) as VoiceCallbackResponse;
	} catch {
		// Keep empty object if body is not JSON.
	}
	return { ok: resp.ok, status: resp.status, data, raw };
}

export default function (pi: ExtensionAPI) {
	// Live voice tools load strictly for live spoken Conversations.
	if ((process.env.ATTACHE_ORIGIN ?? "").trim() !== "voice_live") {
		return;
	}

	pi.registerTool({
		name: "return_to_home",
		label: "Return To Home Voice Agent",
		description:
			"Return the voice satellite to the house voice agent when the speaker asks to switch back. After calling this tool, say a short closing sentence that does not end in a question mark.",
		parameters: Type.Object({}),
		async execute(_toolCallId, _params, signal) {
			try {
				const res = await postInternalVoice("/internal/agent/voice/return-to-home", {}, signal);
				if (!res.ok) {
					const errMsg = res.data.error?.message || res.raw || `return_to_home failed (HTTP ${res.status})`;
					return {
						content: [{ type: "text" as const, text: errMsg }],
						details: { error: true, status: res.status },
						isError: true,
					};
				}
				return {
					content: [
						{
							type: "text" as const,
							text: res.data.message || "Switched back to the house voice agent. Say a short closing sentence that is not a question.",
						},
					],
					details: res.data as Record<string, unknown>,
				};
			} catch (err) {
				return {
					content: [{ type: "text" as const, text: `return_to_home failed: ${err instanceof Error ? err.message : String(err)}` }],
					details: { error: true },
					isError: true,
				};
			}
		},
	});

	pi.registerTool({
		name: "end_conversation",
		label: "End Conversation",
		description:
			"Close the voice satellite's microphone after your next reply. Call it when the speaker is finished, wants you to stop, or was not talking to you. Then say a very short closing sentence that does not end in a question mark.",
		parameters: Type.Object({}),
		async execute(_toolCallId, _params, signal) {
			try {
				const res = await postInternalVoice("/internal/agent/voice/end-conversation", {}, signal);
				if (!res.ok) {
					const errMsg = res.data.error?.message || res.raw || `end_conversation failed (HTTP ${res.status})`;
					return {
						content: [{ type: "text" as const, text: errMsg }],
						details: { error: true, status: res.status },
						isError: true,
					};
				}
				return {
					content: [
						{
							type: "text" as const,
							text: res.data.message || "The microphone will stay closed after this reply. Say a very short closing sentence that is not a question.",
						},
					],
					details: res.data as Record<string, unknown>,
				};
			} catch (err) {
				return {
					content: [{ type: "text" as const, text: `end_conversation failed: ${err instanceof Error ? err.message : String(err)}` }],
					details: { error: true },
					isError: true,
				};
			}
		},
	});

	pi.registerTool({
		name: "identify_speaker",
		label: "Identify Speaker",
		description:
			"Identify which household Member is speaking when they volunteer their name or answer 'Who is this?'. Starts a fresh Conversation for that Member with their personal tools, sign-ins, and Browser Profile and hands the active spoken turn over seamlessly.",
		parameters: Type.Object({
			member: Type.String({
				description: "The spoken name of the household Member.",
			}),
			pending_request: Type.Optional(
				Type.String({
					description: "The speaker's pending request to carry out in their new Conversation.",
				}),
			),
			context: Type.Optional(
				Type.String({
					description: "Brief context summary when continuing from an earlier household turn.",
				}),
			),
		}),
		async execute(_toolCallId, params, signal) {
			try {
				const payload: Record<string, unknown> = {
					member: params.member,
				};
				if (params.pending_request !== undefined && params.pending_request.trim() !== "") {
					payload.pending_request = params.pending_request;
				}
				if (params.context !== undefined && params.context.trim() !== "") {
					payload.context = params.context;
				}

				const res = await postInternalVoice("/internal/agent/voice/identify-speaker", payload, signal);
				if (!res.ok) {
					const errMsg = res.data.error?.message || res.raw || `identify_speaker failed (HTTP ${res.status})`;
					return {
						content: [{ type: "text" as const, text: errMsg }],
						details: { error: true, status: res.status },
						isError: true,
					};
				}
				return {
					content: [{ type: "text" as const, text: res.data.message || "Speaker identification processed." }],
					details: res.data as Record<string, unknown>,
				};
			} catch (err) {
				return {
					content: [{ type: "text" as const, text: `identify_speaker failed: ${err instanceof Error ? err.message : String(err)}` }],
					details: { error: true },
					isError: true,
				};
			}
		},
	});
}
