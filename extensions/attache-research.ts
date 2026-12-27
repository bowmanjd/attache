import type { ExtensionAPI } from "@earendil-works/pi-coding-agent";
import { Type } from "typebox";

const MAX_RESULT_CHARS = 40_000;

async function callResearch(action: string, body: Record<string, unknown>, signal: AbortSignal | undefined) {
	const base = (process.env.ATTACHE_INTERNAL_URL ?? "").trim().replace(/\/+$/, "");
	const token = (process.env.ATTACHE_AGENT_TOKEN ?? "").trim();
	try {
		if (!base || !token) {
			throw new Error("the Attaché callback environment is not configured");
		}
		const resp = await fetch(`${base}/internal/agent/research/${action}`, {
			method: "POST",
			headers: { "Content-Type": "application/json", Authorization: `Bearer ${token}` },
			body: JSON.stringify(body),
			signal,
		});
		const raw = await resp.text();
		if (!resp.ok) {
			throw new Error(`HTTP ${resp.status}: ${raw.slice(0, 500)}`);
		}
		const text = raw.length > MAX_RESULT_CHARS ? `${raw.slice(0, MAX_RESULT_CHARS)}\n\n[Truncated]` : raw;
		return { content: [{ type: "text" as const, text }], details: { status: resp.status } };
	} catch (err) {
		const msg = err instanceof Error ? err.message : String(err);
		return {
			content: [{ type: "text" as const, text: `Research request failed: ${msg}` }],
			details: { error: true },
			isError: true,
		};
	}
}

export default function (pi: ExtensionAPI) {
	pi.registerTool({
		name: "start_research",
		label: "Start Research",
		description:
			"Start in-depth research that runs on its own in a separate conversation and may take many minutes. The person is notified with a link to the result when it is done. Use it when someone asks for deep or thorough research, or asks to be told later. Do not use it for questions a few searches can answer now. After it starts, say so briefly and do not do the work yourself.",
		parameters: Type.Object({
			title: Type.String({ description: "Short title, shown in the notification" }),
			task: Type.String({
				description:
					"Complete instructions. The research cannot see this conversation, so include every relevant detail, constraint and preference from it.",
			}),
			for_everyone: Type.Optional(
				Type.Boolean({
					description:
						"Only for live voice when the speaker is not identified: true if they said it is for everyone, or would not say who they are when asked.",
				}),
			),
		}),
		async execute(_toolCallId, params, signal) {
			return callResearch("start", params, signal);
		},
	});

	pi.registerTool({
		name: "check_research",
		label: "Check Research",
		description: "List recent research tasks and their status. With an id, also return the result of a finished task.",
		parameters: Type.Object({
			id: Type.Optional(Type.String({ description: "Task id from an earlier result" })),
		}),
		async execute(_toolCallId, params, signal) {
			return callResearch("check", params, signal);
		},
	});

	pi.registerTool({
		name: "cancel_research",
		label: "Cancel Research",
		description: "Cancel running research when someone asks. Without an id, cancels the most recent task still running.",
		parameters: Type.Object({
			id: Type.Optional(Type.String({ description: "Task id from an earlier result" })),
		}),
		async execute(_toolCallId, params, signal) {
			return callResearch("cancel", params, signal);
		},
	});
}
