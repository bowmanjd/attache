import type { ExtensionAPI } from "@earendil-works/pi-coding-agent";
import { Type } from "typebox";

interface GatewayErrorEnvelope {
	error?: {
		code?: string;
		message?: string;
		details?: Record<string, unknown>;
	};
}

interface GatewayCallResult {
	ok: boolean;
	status: number;
	data: Record<string, unknown>;
	errorCode?: string;
	errorMessage?: string;
}

function internalBaseURL(): string {
	return (process.env.ATTACHE_INTERNAL_URL ?? "").trim().replace(/\/+$/, "");
}

function agentToken(): string {
	return (process.env.ATTACHE_AGENT_TOKEN ?? "").trim();
}

async function callBrowserGateway(
	path: string,
	payload: Record<string, unknown>,
	signal?: AbortSignal,
): Promise<GatewayCallResult> {
	const base = internalBaseURL();
	const token = agentToken();
	if (!base || !token) {
		return {
			ok: false,
			status: 0,
			data: {},
			errorCode: "gateway_unavailable",
			errorMessage: "Browser tools are unavailable: gateway callback environment is not set.",
		};
	}

	try {
		const resp = await fetch(`${base}${path}`, {
			method: "POST",
			headers: {
				"Content-Type": "application/json",
				Accept: "application/json",
				Authorization: `Bearer ${token}`,
			},
			body: JSON.stringify(payload),
			signal,
		});

		const raw = await resp.text();
		let parsed: Record<string, unknown> = {};
		try {
			parsed = JSON.parse(raw) as Record<string, unknown>;
		} catch {
			// Keep empty object for non-JSON responses.
		}

		if (!resp.ok) {
			const env = parsed as GatewayErrorEnvelope;
			return {
				ok: false,
				status: resp.status,
				data: parsed,
				errorCode: env.error?.code,
				errorMessage: env.error?.message || raw.trim() || `Browser request failed (HTTP ${resp.status}).`,
			};
		}

		return {
			ok: true,
			status: resp.status,
			data: parsed,
		};
	} catch (err) {
		return {
			ok: false,
			status: 0,
			data: {},
			errorCode: "network_error",
			errorMessage: `Browser request failed: ${err instanceof Error ? err.message : String(err)}`,
		};
	}
}

function errorToolResult(res: GatewayCallResult) {
	return {
		content: [{ type: "text" as const, text: res.errorMessage || "Browser tool call failed." }],
		details: {
			error: true,
			status: res.status,
			code: res.errorCode,
		},
		isError: true,
	};
}

function formatJSONText(data: Record<string, unknown>): string {
	if (typeof data.snapshot === "string") {
		const lines: string[] = [];
		if (typeof data.url === "string" && data.url) {
			lines.push(`URL: ${data.url}`);
		}
		if (typeof data.tab_id === "string" && data.tab_id) {
			lines.push(`Tab: ${data.tab_id}`);
		}
		lines.push("", data.snapshot);
		if (data.has_more && typeof data.next_offset === "number") {
			lines.push("", `[Snapshot truncated; call browser_snapshot with offset: ${data.next_offset} for more]`);
		}
		return lines.join("\n").trim();
	}
	return JSON.stringify(data, null, 2);
}

export default function (pi: ExtensionAPI) {
	pi.registerTool({
		name: "browser_navigate",
		label: "Browser Navigate",
		description: "Open a URL in the active tab (creating a new tab in this Conversation's tab group if none is open).",
		parameters: Type.Object({
			url: Type.String({ description: "HTTP or HTTPS URL to open" }),
			tab_id: Type.Optional(Type.String({ description: "Optional tab ID to navigate instead of the active tab" })),
		}),
		async execute(_toolCallId, params, signal) {
			const res = await callBrowserGateway("/internal/agent/browser/navigate", { url: params.url, tab_id: params.tab_id }, signal);
			if (!res.ok) return errorToolResult(res);
			return {
				content: [{ type: "text" as const, text: formatJSONText(res.data) }],
				details: res.data,
			};
		},
	});

	pi.registerTool({
		name: "browser_snapshot",
		label: "Browser Snapshot",
		description: "Read the accessibility snapshot of the active tab with e1-style element references.",
		parameters: Type.Object({
			tab_id: Type.Optional(Type.String({ description: "Optional tab ID to snapshot instead of the active tab" })),
			offset: Type.Optional(Type.Number({ description: "Optional character offset for paginated snapshots" })),
		}),
		async execute(_toolCallId, params, signal) {
			const res = await callBrowserGateway("/internal/agent/browser/snapshot", { tab_id: params.tab_id, offset: params.offset }, signal);
			if (!res.ok) return errorToolResult(res);
			return {
				content: [{ type: "text" as const, text: formatJSONText(res.data) }],
				details: res.data,
			};
		},
	});

	pi.registerTool({
		name: "browser_click",
		label: "Browser Click",
		description: "Click an element identified by an accessibility ref from browser_snapshot.",
		parameters: Type.Object({
			ref: Type.String({ description: "Element reference from browser_snapshot (for example e12)" }),
			tab_id: Type.Optional(Type.String({ description: "Optional tab ID" })),
			double_click: Type.Optional(Type.Boolean({ description: "Set true to double-click" })),
		}),
		async execute(_toolCallId, params, signal) {
			const res = await callBrowserGateway(
				"/internal/agent/browser/click",
				{ ref: params.ref, tab_id: params.tab_id, double_click: params.double_click },
				signal,
			);
			if (!res.ok) return errorToolResult(res);
			return {
				content: [{ type: "text" as const, text: formatJSONText(res.data) }],
				details: res.data,
			};
		},
	});

	pi.registerTool({
		name: "browser_type",
		label: "Browser Type",
		description: "Type text into an input element identified by an accessibility ref.",
		parameters: Type.Object({
			ref: Type.String({ description: "Element reference from browser_snapshot" }),
			text: Type.String({ description: "Text to type into the element" }),
			tab_id: Type.Optional(Type.String({ description: "Optional tab ID" })),
			clear: Type.Optional(Type.Boolean({ description: "Clear existing field value before typing" })),
			submit: Type.Optional(Type.Boolean({ description: "Press Enter after typing" })),
		}),
		async execute(_toolCallId, params, signal) {
			const res = await callBrowserGateway(
				"/internal/agent/browser/type",
				{
					ref: params.ref,
					text: params.text,
					tab_id: params.tab_id,
					clear: params.clear,
					submit: params.submit,
				},
				signal,
			);
			if (!res.ok) return errorToolResult(res);
			return {
				content: [{ type: "text" as const, text: formatJSONText(res.data) }],
				details: res.data,
			};
		},
	});

	pi.registerTool({
		name: "browser_press",
		label: "Browser Press",
		description: "Press a keyboard key in the active tab (for example Enter, Tab, Escape).",
		parameters: Type.Object({
			key: Type.String({ description: "Key name to press" }),
			tab_id: Type.Optional(Type.String({ description: "Optional tab ID" })),
		}),
		async execute(_toolCallId, params, signal) {
			const res = await callBrowserGateway("/internal/agent/browser/press", { key: params.key, tab_id: params.tab_id }, signal);
			if (!res.ok) return errorToolResult(res);
			return {
				content: [{ type: "text" as const, text: formatJSONText(res.data) }],
				details: res.data,
			};
		},
	});

	pi.registerTool({
		name: "browser_select",
		label: "Browser Select",
		description: "Select an option value in a dropdown element identified by an accessibility ref.",
		parameters: Type.Object({
			ref: Type.String({ description: "Element reference from browser_snapshot" }),
			value: Type.String({ description: "Option value or visible label to select" }),
			tab_id: Type.Optional(Type.String({ description: "Optional tab ID" })),
		}),
		async execute(_toolCallId, params, signal) {
			const res = await callBrowserGateway(
				"/internal/agent/browser/select",
				{ ref: params.ref, value: params.value, tab_id: params.tab_id },
				signal,
			);
			if (!res.ok) return errorToolResult(res);
			return {
				content: [{ type: "text" as const, text: formatJSONText(res.data) }],
				details: res.data,
			};
		},
	});

	pi.registerTool({
		name: "browser_scroll",
		label: "Browser Scroll",
		description: "Scroll the active browser tab in a direction.",
		parameters: Type.Object({
			direction: Type.Union([
				Type.Literal("up"),
				Type.Literal("down"),
				Type.Literal("left"),
				Type.Literal("right"),
			]),
			amount: Type.Optional(Type.Number({ description: "Scroll distance in pixels (default 500)" })),
			tab_id: Type.Optional(Type.String({ description: "Optional tab ID" })),
		}),
		async execute(_toolCallId, params, signal) {
			const res = await callBrowserGateway(
				"/internal/agent/browser/scroll",
				{ direction: params.direction, amount: params.amount, tab_id: params.tab_id },
				signal,
			);
			if (!res.ok) return errorToolResult(res);
			return {
				content: [{ type: "text" as const, text: formatJSONText(res.data) }],
				details: res.data,
			};
		},
	});

	pi.registerTool({
		name: "browser_back",
		label: "Browser Back",
		description: "Navigate back one step in browser history on the active tab.",
		parameters: Type.Object({
			tab_id: Type.Optional(Type.String({ description: "Optional tab ID" })),
		}),
		async execute(_toolCallId, params, signal) {
			const res = await callBrowserGateway("/internal/agent/browser/back", { tab_id: params.tab_id }, signal);
			if (!res.ok) return errorToolResult(res);
			return {
				content: [{ type: "text" as const, text: formatJSONText(res.data) }],
				details: res.data,
			};
		},
	});

	pi.registerTool({
		name: "browser_wait",
		label: "Browser Wait",
		description: "Wait for a selector/text to appear on the page or wait a specified number of milliseconds.",
		parameters: Type.Object({
			selector: Type.Optional(Type.String({ description: "Optional CSS selector or snapshot text to wait for" })),
			ms: Type.Optional(Type.Number({ description: "Optional wait duration or timeout in milliseconds" })),
			tab_id: Type.Optional(Type.String({ description: "Optional tab ID" })),
		}),
		async execute(_toolCallId, params, signal) {
			const res = await callBrowserGateway(
				"/internal/agent/browser/wait",
				{ selector: params.selector, ms: params.ms, tab_id: params.tab_id },
				signal,
			);
			if (!res.ok) return errorToolResult(res);
			return {
				content: [{ type: "text" as const, text: formatJSONText(res.data) }],
				details: res.data,
			};
		},
	});

	pi.registerTool({
		name: "browser_screenshot",
		label: "Browser Screenshot",
		description: "Capture a screenshot of the active tab as an inline image (requires a vision-capable active model).",
		parameters: Type.Object({
			tab_id: Type.Optional(Type.String({ description: "Optional tab ID" })),
			full_page: Type.Optional(Type.Boolean({ description: "Capture the full scrollable page" })),
		}),
		async execute(_toolCallId, params, signal) {
			const res = await callBrowserGateway(
				"/internal/agent/browser/screenshot",
				{ tab_id: params.tab_id, full_page: params.full_page },
				signal,
			);
			if (!res.ok) {
				if (res.errorCode === "model_lacks_vision") {
					return {
						content: [
							{
								type: "text" as const,
								text:
									res.errorMessage ||
									"The active model cannot read images, so browser_screenshot is unavailable. Use browser_snapshot instead, or ask the user to switch to a vision-capable model.",
							},
						],
						details: { error: true, code: "model_lacks_vision" },
						isError: true,
					};
				}
				return errorToolResult(res);
			}

			const base64Data = typeof res.data.data === "string" ? res.data.data : "";
			const mimeType = typeof res.data.mime_type === "string" && res.data.mime_type ? res.data.mime_type : "image/png";
			if (!base64Data) {
				return {
					content: [{ type: "text" as const, text: "Screenshot response did not contain image data." }],
					details: { error: true },
					isError: true,
				};
			}
			return {
				content: [{ type: "image" as const, data: base64Data, mimeType }],
				details: { tab_id: res.data.tab_id, mime_type: mimeType, size_bytes: res.data.size_bytes },
			};
		},
	});

	pi.registerTool({
		name: "browser_tabs",
		label: "Browser Tabs",
		description: "List, open, activate, or close tabs in this Conversation's tab group.",
		parameters: Type.Object({
			action: Type.Union([
				Type.Literal("list"),
				Type.Literal("open"),
				Type.Literal("close"),
				Type.Literal("activate"),
			]),
			tab_id: Type.Optional(Type.String({ description: "Tab ID for close or activate actions" })),
			url: Type.Optional(Type.String({ description: "Optional URL when opening a new tab" })),
		}),
		async execute(_toolCallId, params, signal) {
			const res = await callBrowserGateway(
				"/internal/agent/browser/tabs",
				{ action: params.action, tab_id: params.tab_id, url: params.url },
				signal,
			);
			if (!res.ok) return errorToolResult(res);
			return {
				content: [{ type: "text" as const, text: formatJSONText(res.data) }],
				details: res.data,
			};
		},
	});

	pi.registerTool({
		name: "request_user_driven_browsing",
		label: "Request User-Driven Browsing",
		description:
			"Ask a family Member to take over the browser for a login, CAPTCHA, or manual step. After calling this tool, briefly tell the user what you need and end your turn cleanly without calling more browser tools.",
		parameters: Type.Object({
			reason: Type.String({ description: "Short explanation of why human help is needed in the browser" }),
			url: Type.Optional(Type.String({ description: "Optional URL where help is needed" })),
			tab_id: Type.Optional(Type.String({ description: "Optional tab ID to raise for the user" })),
		}),
		async execute(_toolCallId, params, signal) {
			const res = await callBrowserGateway(
				"/internal/agent/browser/request-help",
				{ reason: params.reason, url: params.url, tab_id: params.tab_id },
				signal,
			);
			if (!res.ok) return errorToolResult(res);
			const instruction =
				typeof res.data.instruction === "string" && res.data.instruction
					? res.data.instruction
					: "Help request posted. Briefly tell the user what you need in the browser and end your turn without calling more browser tools.";
			return {
				content: [{ type: "text" as const, text: instruction }],
				details: res.data,
			};
		},
	});
}
