import type { ExtensionAPI } from "@earendil-works/pi-coding-agent";
import { Type } from "typebox";

function haBaseURL(): string {
	return (process.env.ATTACHE_HA_URL ?? "").trim().replace(/\/+$/, "");
}

async function haFetch(
	method: string,
	path: string,
	body: unknown | undefined,
	signal: AbortSignal | undefined,
): Promise<{ ok: boolean; status: number; contentType: string; text: string }> {
	const base = haBaseURL();
	if (!base) {
		throw new Error("Home Assistant URL is not configured (ATTACHE_HA_URL is empty).");
	}
	const normalizedPath = path.startsWith("/") ? path : `/${path}`;
	const headers: Record<string, string> = {
		Accept: "application/json, text/plain",
	};
	let encodedBody: string | undefined;
	if (body !== undefined) {
		headers["Content-Type"] = "application/json";
		encodedBody = JSON.stringify(body);
	}
	const resp = await fetch(`${base}${normalizedPath}`, {
		method: method.toUpperCase(),
		headers,
		body: encodedBody,
		signal,
	});
	const contentType = resp.headers.get("content-type") ?? "";
	const text = await resp.text();
	return { ok: resp.ok, status: resp.status, contentType, text };
}

function formatResult(text: string, maxChars = 40_000): string {
	if (text.length <= maxChars) return text;
	return `${text.slice(0, maxChars)}\n\n[Truncated at ${maxChars} characters]`;
}

function errorResult(message: string, details: Record<string, unknown> = {}) {
	return {
		content: [{ type: "text" as const, text: message }],
		details: { error: true, ...details },
		isError: true,
	};
}

export default function (pi: ExtensionAPI) {
	pi.registerTool({
		name: "ha_states",
		label: "Home Assistant States",
		description: "Read Home Assistant entity state(s) via the REST API.",
		parameters: Type.Object({
			entity_id: Type.Optional(Type.String({ description: "Specific entity ID to read (for example light.kitchen)" })),
			domain: Type.Optional(Type.String({ description: "Optional domain filter (for example light, sensor, climate)" })),
			prefix: Type.Optional(Type.String({ description: "Optional entity_id prefix filter" })),
		}),
		async execute(_toolCallId, params, signal) {
			try {
				if (params.entity_id) {
					const res = await haFetch("GET", `/api/states/${encodeURIComponent(params.entity_id)}`, undefined, signal);
					if (!res.ok) {
						return errorResult(`Home Assistant error (HTTP ${res.status}): ${res.text}`, { status: res.status });
					}
					return {
						content: [{ type: "text", text: formatResult(res.text) }],
						details: { status: res.status },
					};
				}

				const res = await haFetch("GET", "/api/states", undefined, signal);
				if (!res.ok) {
					return errorResult(`Home Assistant error (HTTP ${res.status}): ${res.text}`, { status: res.status });
				}
				let states = JSON.parse(res.text) as Array<{ entity_id?: string }>;
				if (params.domain) {
					const domainPrefix = `${params.domain.toLowerCase()}.`;
					states = states.filter((s) => (s.entity_id ?? "").toLowerCase().startsWith(domainPrefix));
				}
				if (params.prefix) {
					const pfx = params.prefix.toLowerCase();
					states = states.filter((s) => (s.entity_id ?? "").toLowerCase().startsWith(pfx));
				}
				return {
					content: [{ type: "text", text: formatResult(JSON.stringify(states, null, 2)) }],
					details: { status: res.status, count: states.length },
				};
			} catch (err) {
				return errorResult(`Home Assistant request failed: ${err instanceof Error ? err.message : String(err)}`);
			}
		},
	});

	pi.registerTool({
		name: "ha_call_service",
		label: "Home Assistant Call Service",
		description: "Invoke a Home Assistant service via the REST API.",
		parameters: Type.Object({
			domain: Type.String({ description: "Service domain (for example light, switch, climate)" }),
			service: Type.String({ description: "Service name (for example turn_on, turn_off, set_temperature)" }),
			target: Type.Optional(Type.Record(Type.String(), Type.Unknown(), { description: "Optional target fields (entity_id, area_id, device_id)" })),
			data: Type.Optional(Type.Record(Type.String(), Type.Unknown(), { description: "Optional service data fields" })),
			return_response: Type.Optional(Type.Boolean({ description: "Request response data from services that support it" })),
		}),
		async execute(_toolCallId, params, signal) {
			try {
				const query = params.return_response ? "?return_response" : "";
				const path = `/api/services/${encodeURIComponent(params.domain)}/${encodeURIComponent(params.service)}${query}`;
				const payload = { ...(params.target ?? {}), ...(params.data ?? {}) };
				const res = await haFetch("POST", path, payload, signal);
				if (!res.ok) {
					return errorResult(`Home Assistant service error (HTTP ${res.status}): ${res.text}`, { status: res.status });
				}
				return {
					content: [{ type: "text", text: formatResult(res.text || "ok") }],
					details: { status: res.status },
				};
			} catch (err) {
				return errorResult(`Home Assistant service call failed: ${err instanceof Error ? err.message : String(err)}`);
			}
		},
	});

	pi.registerTool({
		name: "ha_template",
		label: "Home Assistant Template",
		description: "Render a Home Assistant Jinja2 template via POST /api/template (useful for areas, floors, devices, and labels).",
		parameters: Type.Object({
			template: Type.String({ description: "Jinja2 template string to evaluate in Home Assistant" }),
		}),
		async execute(_toolCallId, params, signal) {
			try {
				const res = await haFetch("POST", "/api/template", { template: params.template }, signal);
				if (!res.ok) {
					return errorResult(`Home Assistant template error (HTTP ${res.status}): ${res.text}`, { status: res.status });
				}
				return {
					content: [{ type: "text", text: formatResult(res.text) }],
					details: { status: res.status },
				};
			} catch (err) {
				return errorResult(`Home Assistant template failed: ${err instanceof Error ? err.message : String(err)}`);
			}
		},
	});

	pi.registerTool({
		name: "ha_history",
		label: "Home Assistant History",
		description: "Read state history for one or more Home Assistant entities via GET /api/history/period.",
		parameters: Type.Object({
			entity_ids: Type.Array(Type.String(), { description: "Entity IDs to retrieve history for" }),
			start_time: Type.Optional(Type.String({ description: "Optional ISO 8601 start timestamp" })),
			end_time: Type.Optional(Type.String({ description: "Optional ISO 8601 end timestamp" })),
			minimal_response: Type.Optional(Type.Boolean({ description: "Return minimal attributes (default true)" })),
		}),
		async execute(_toolCallId, params, signal) {
			if (!params.entity_ids || params.entity_ids.length === 0) {
				return errorResult("entity_ids must contain at least one entity ID.");
			}
			try {
				const basePath = params.start_time
					? `/api/history/period/${encodeURIComponent(params.start_time)}`
					: "/api/history/period";
				const query = new URLSearchParams();
				query.set("filter_entity_id", params.entity_ids.join(","));
				if (params.end_time) {
					query.set("end_time", params.end_time);
				}
				if (params.minimal_response !== false) {
					query.set("minimal_response", "");
				}
				const res = await haFetch("GET", `${basePath}?${query.toString()}`, undefined, signal);
				if (!res.ok) {
					return errorResult(`Home Assistant history error (HTTP ${res.status}): ${res.text}`, { status: res.status });
				}
				return {
					content: [{ type: "text", text: formatResult(res.text) }],
					details: { status: res.status },
				};
			} catch (err) {
				return errorResult(`Home Assistant history failed: ${err instanceof Error ? err.message : String(err)}`);
			}
		},
	});

	pi.registerTool({
		name: "ha_calendars",
		label: "Home Assistant Calendars",
		description: "List Home Assistant calendars or fetch events for a calendar entity over a date range.",
		parameters: Type.Object({
			calendar_entity_id: Type.Optional(Type.String({ description: "Optional calendar entity ID (omit to list all calendars)" })),
			start: Type.Optional(Type.String({ description: "Optional ISO 8601 range start (defaults to now)" })),
			end: Type.Optional(Type.String({ description: "Optional ISO 8601 range end (defaults to 7 days from start)" })),
		}),
		async execute(_toolCallId, params, signal) {
			try {
				if (!params.calendar_entity_id) {
					const res = await haFetch("GET", "/api/calendars", undefined, signal);
					if (!res.ok) {
						return errorResult(`Home Assistant calendars error (HTTP ${res.status}): ${res.text}`, { status: res.status });
					}
					return {
						content: [{ type: "text", text: formatResult(res.text) }],
						details: { status: res.status },
					};
				}

				const now = new Date();
				const startISO = params.start || now.toISOString();
				const endISO = params.end || new Date(Date.parse(startISO) + 7 * 24 * 60 * 60 * 1000).toISOString();
				const query = new URLSearchParams({ start: startISO, end: endISO });
				const path = `/api/calendars/${encodeURIComponent(params.calendar_entity_id)}?${query.toString()}`;
				const res = await haFetch("GET", path, undefined, signal);
				if (!res.ok) {
					return errorResult(`Home Assistant calendar events error (HTTP ${res.status}): ${res.text}`, { status: res.status });
				}
				return {
					content: [{ type: "text", text: formatResult(res.text) }],
					details: { status: res.status },
				};
			} catch (err) {
				return errorResult(`Home Assistant calendars failed: ${err instanceof Error ? err.message : String(err)}`);
			}
		},
	});

	pi.registerTool({
		name: "ha_request",
		label: "Home Assistant REST Request",
		description: "Send a REST API request to any Home Assistant /api/... endpoint (REST only; WebSocket endpoints are not supported).",
		parameters: Type.Object({
			method: Type.String({ description: "HTTP method: GET, POST, PUT, PATCH, or DELETE" }),
			path: Type.String({ description: "REST API path starting with /api/" }),
			body: Type.Optional(Type.Unknown({ description: "Optional JSON request body" })),
		}),
		async execute(_toolCallId, params, signal) {
			const method = params.method.trim().toUpperCase();
			if (!["GET", "POST", "PUT", "PATCH", "DELETE"].includes(method)) {
				return errorResult(`Unsupported HTTP method: ${params.method}`);
			}
			const path = params.path.trim();
			if (!path.startsWith("/api/")) {
				return errorResult("Path must start with /api/.");
			}
			if (path === "/api/websocket" || path.startsWith("/api/websocket?")) {
				return errorResult("Home Assistant WebSocket API is not supported; use REST endpoints only.");
			}
			try {
				const res = await haFetch(method, path, params.body, signal);
				if (!res.ok) {
					return errorResult(`Home Assistant REST error (HTTP ${res.status}): ${res.text}`, { status: res.status });
				}
				return {
					content: [{ type: "text", text: formatResult(res.text || "ok") }],
					details: { status: res.status },
				};
			} catch (err) {
				return errorResult(`Home Assistant REST request failed: ${err instanceof Error ? err.message : String(err)}`);
			}
		},
	});
}
