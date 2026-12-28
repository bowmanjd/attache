import type { ExtensionAPI } from "@earendil-works/pi-coding-agent";
import { Type } from "typebox";

async function callHistory(action: string, body: Record<string, unknown>, signal: AbortSignal | undefined) {
	const base = (process.env.ATTACHE_INTERNAL_URL ?? "").trim().replace(/\/+$/, "");
	const token = (process.env.ATTACHE_AGENT_TOKEN ?? "").trim();
	try {
		if (!base || !token) {
			throw new Error("the Attaché callback environment is not configured");
		}
		const resp = await fetch(`${base}/internal/agent/history/${action}`, {
			method: "POST",
			headers: { "Content-Type": "application/json", Authorization: `Bearer ${token}` },
			body: JSON.stringify(body),
			signal,
		});
		const text = await resp.text();
		if (!resp.ok) {
			throw new Error(`HTTP ${resp.status}: ${text.slice(0, 500)}`);
		}
		return { content: [{ type: "text" as const, text }], details: { status: resp.status } };
	} catch (err) {
		const msg = err instanceof Error ? err.message : String(err);
		return {
			content: [{ type: "text" as const, text: `Conversation history request failed: ${msg}` }],
			details: { error: true },
			isError: true,
		};
	}
}

export default function (pi: ExtensionAPI) {
	pi.registerTool({
		name: "search_conversations",
		label: "Search Conversations",
		description:
			"Search the household's past conversations with you, from the web chat and voice. Use it when someone refers to something said, asked, found or done before that is not in this conversation. Give words, dates, or both; with neither, it lists the most recent conversations. Use read_conversation to read one that it finds.",
		parameters: Type.Object({
			words: Type.Optional(
				Type.String({
					description:
						"A few distinctive words that were probably used. Conversations with only some of them are also found. If nothing fits, try other words for the same thing.",
				}),
			),
			from: Type.Optional(Type.String({ description: "First day to include, as YYYY-MM-DD" })),
			to: Type.Optional(Type.String({ description: "Last day to include, as YYYY-MM-DD" })),
			limit: Type.Optional(Type.Integer({ description: "Most conversations to return (default 10, at most 50)" })),
		}),
		async execute(_toolCallId, params, signal) {
			return callHistory("search", params, signal);
		},
	});

	pi.registerTool({
		name: "read_conversation",
		label: "Read Conversation",
		description:
			"Read a past conversation. Set include_steps to also see your thinking and tool calls, for example to explain why you did something or what went wrong.",
		parameters: Type.Object({
			id: Type.String({ description: "The id from search_conversations, or the conversation's web address" }),
			include_steps: Type.Optional(Type.Boolean({ description: "Also show your thinking and tool calls" })),
			start_at: Type.Optional(
				Type.Integer({ description: "Where to continue in a long conversation, as given at the end of the previous part" }),
			),
		}),
		async execute(_toolCallId, params, signal) {
			return callHistory("read", params, signal);
		},
	});
}
