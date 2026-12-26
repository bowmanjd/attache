import type { ExtensionAPI } from "@earendil-works/pi-coding-agent";
import { Type } from "typebox";

const DEFAULT_MAX_RESULTS = 5;
const DEFAULT_MAX_CHARS = 20_000;
const MAX_FETCH_BYTES = 2 * 1024 * 1024;

function searchBaseURL(): string {
	return (process.env.ATTACHE_WEB_SEARCH_URL ?? "").trim().replace(/\/+$/, "");
}

function searchMode(): "tavily" | "searxng" {
	const raw = (process.env.ATTACHE_WEB_SEARCH_MODE ?? "tavily").trim().toLowerCase();
	return raw === "searxng" ? "searxng" : "tavily";
}

interface SearchHit {
	title: string;
	url: string;
	content: string;
	rawContent?: string;
}

function formatSearchResults(query: string, answer: string | undefined, hits: SearchHit[]): string {
	const lines: string[] = [];
	if (answer && answer.trim()) {
		lines.push(`Summary: ${answer.trim()}`, "");
	}
	if (hits.length === 0) {
		lines.push(`No results found for "${query}".`);
		return lines.join("\n");
	}
	for (let i = 0; i < hits.length; i++) {
		const hit = hits[i];
		lines.push(`${i + 1}. ${hit.title || hit.url}`);
		if (hit.url) {
			lines.push(`   URL: ${hit.url}`);
		}
		if (hit.content) {
			lines.push(`   ${hit.content.replace(/\s+/g, " ").trim()}`);
		}
		if (hit.rawContent) {
			const trimmedRaw = hit.rawContent.trim().slice(0, 2000);
			lines.push(`   Content: ${trimmedRaw}`);
		}
		lines.push("");
	}
	return lines.join("\n").trim();
}

function decodeHTMLEntities(text: string): string {
	const named: Record<string, string> = {
		"&amp;": "&",
		"&lt;": "<",
		"&gt;": ">",
		"&quot;": '"',
		"&#39;": "'",
		"&apos;": "'",
		"&nbsp;": " ",
	};
	return text
		.replace(/&(amp|lt|gt|quot|apos|nbsp|#39);/gi, (m) => named[m.toLowerCase()] ?? m)
		.replace(/&#(\d+);/g, (_m, dec) => {
			const code = Number.parseInt(dec, 10);
			return Number.isFinite(code) && code > 0 && code <= 0x10ffff ? String.fromCodePoint(code) : "";
		})
		.replace(/&#x([0-9a-f]+);/gi, (_m, hex) => {
			const code = Number.parseInt(hex, 16);
			return Number.isFinite(code) && code > 0 && code <= 0x10ffff ? String.fromCodePoint(code) : "";
		});
}

function htmlToCleanText(html: string): string {
	let text = html
		.replace(/<!--[\s\S]*?-->/g, " ")
		.replace(/<(script|style|noscript|svg|template)\b[^>]*>[\s\S]*?<\/\1>/gi, " ");

	text = text
		.replace(/<h([1-6])\b[^>]*>([\s\S]*?)<\/h\1>/gi, (_m, level, inner) => {
			const hashes = "#".repeat(Number(level));
			return `\n\n${hashes} ${inner.replace(/<[^>]+>/g, " ").trim()}\n\n`;
		})
		.replace(/<a\b[^>]*href=["']([^"']+)["'][^>]*>([\s\S]*?)<\/a>/gi, (_m, href, inner) => {
			const label = inner.replace(/<[^>]+>/g, " ").replace(/\s+/g, " ").trim();
			if (!label) return href;
			if (label === href) return href;
			return `${label} (${href})`;
		})
		.replace(/<li\b[^>]*>/gi, "\n- ")
		.replace(/<br\s*\/?>/gi, "\n")
		.replace(/<\/(p|div|section|article|header|footer|main|blockquote|tr|pre|ul|ol|table)>/gi, "\n\n")
		.replace(/<[^>]+>/g, " ");

	text = decodeHTMLEntities(text);

	return text
		.replace(/\r\n/g, "\n")
		.replace(/[ \t]+\n/g, "\n")
		.replace(/\n[ \t]+/g, "\n")
		.replace(/[ \t]{2,}/g, " ")
		.replace(/\n{3,}/g, "\n\n")
		.trim();
}

async function readBoundedText(response: Response, maxBytes: number): Promise<string> {
	if (!response.body) {
		return response.text();
	}
	const reader = response.body.getReader();
	const chunks: Uint8Array[] = [];
	let total = 0;
	while (true) {
		const { done, value } = await reader.read();
		if (done || !value) break;
		const remaining = maxBytes - total;
		if (remaining <= 0) {
			await reader.cancel();
			break;
		}
		if (value.byteLength > remaining) {
			chunks.push(value.subarray(0, remaining));
			total += remaining;
			await reader.cancel();
			break;
		}
		chunks.push(value);
		total += value.byteLength;
	}
	const merged = new Uint8Array(total);
	let offset = 0;
	for (const chunk of chunks) {
		merged.set(chunk, offset);
		offset += chunk.byteLength;
	}
	return new TextDecoder("utf-8", { fatal: false }).decode(merged);
}

export default function (pi: ExtensionAPI) {
	pi.registerTool({
		name: "web_search",
		label: "Web Search",
		description: "Search the web using Attaché's configured search backend.",
		parameters: Type.Object({
			query: Type.String({ description: "Search query text" }),
			max_results: Type.Optional(Type.Number({ description: "Maximum number of results to return (default 5)" })),
			search_depth: Type.Optional(Type.String({ description: "Search depth: basic or advanced (tavily mode)" })),
			include_raw_content: Type.Optional(Type.Boolean({ description: "Include raw page snippets when supported" })),
		}),
		async execute(_toolCallId, params, signal) {
			const baseURL = searchBaseURL();
			if (!baseURL) {
				return {
					content: [{ type: "text", text: "Web search is not configured (ATTACHE_WEB_SEARCH_URL is empty)." }],
					details: { error: true },
					isError: true,
				};
			}

			const maxResults = Math.max(1, Math.min(20, Math.floor(params.max_results ?? DEFAULT_MAX_RESULTS)));
			const mode = searchMode();

			try {
				if (mode === "searxng") {
					const endpoint = `${baseURL}/search?q=${encodeURIComponent(params.query)}&format=json`;
					const resp = await fetch(endpoint, {
						method: "GET",
						headers: { Accept: "application/json" },
						signal,
					});
					if (!resp.ok) {
						const body = await resp.text();
						return {
							content: [{ type: "text", text: `Search failed (HTTP ${resp.status}): ${body.slice(0, 500)}` }],
							details: { status: resp.status, mode },
							isError: true,
						};
					}
					const data = (await resp.json()) as {
						results?: Array<{ title?: string; url?: string; content?: string }>;
					};
					const hits: SearchHit[] = (data.results ?? []).slice(0, maxResults).map((r) => ({
						title: r.title ?? "",
						url: r.url ?? "",
						content: r.content ?? "",
					}));
					return {
						content: [{ type: "text", text: formatSearchResults(params.query, undefined, hits) }],
						details: { mode, count: hits.length },
					};
				}

				const payload: Record<string, unknown> = {
					query: params.query,
					max_results: maxResults,
				};
				if (params.search_depth) {
					payload.search_depth = params.search_depth;
				}
				if (params.include_raw_content !== undefined) {
					payload.include_raw_content = params.include_raw_content;
				}

				const resp = await fetch(`${baseURL}/search`, {
					method: "POST",
					headers: {
						"Content-Type": "application/json",
						Accept: "application/json",
					},
					body: JSON.stringify(payload),
					signal,
				});
				if (!resp.ok) {
					const body = await resp.text();
					return {
						content: [{ type: "text", text: `Search failed (HTTP ${resp.status}): ${body.slice(0, 500)}` }],
						details: { status: resp.status, mode },
						isError: true,
					};
				}
				const data = (await resp.json()) as {
					answer?: string;
					results?: Array<{ title?: string; url?: string; content?: string; raw_content?: string }>;
				};
				const hits: SearchHit[] = (data.results ?? []).slice(0, maxResults).map((r) => ({
					title: r.title ?? "",
					url: r.url ?? "",
					content: r.content ?? "",
					rawContent: params.include_raw_content ? r.raw_content : undefined,
				}));
				return {
					content: [{ type: "text", text: formatSearchResults(params.query, data.answer, hits) }],
					details: { mode, count: hits.length },
				};
			} catch (err) {
				const msg = err instanceof Error ? err.message : String(err);
				return {
					content: [{ type: "text", text: `Web search error: ${msg}` }],
					details: { error: true, mode },
					isError: true,
				};
			}
		},
	});

	pi.registerTool({
		name: "web_fetch",
		label: "Web Fetch",
		description: "Fetch a static web page over HTTP/HTTPS and return bounded clean text.",
		parameters: Type.Object({
			url: Type.String({ description: "HTTP or HTTPS URL to fetch" }),
			max_chars: Type.Optional(Type.Number({ description: "Maximum characters to return (default 20000)" })),
		}),
		async execute(_toolCallId, params, signal) {
			let parsed: URL;
			try {
				parsed = new URL(params.url);
			} catch {
				return {
					content: [{ type: "text", text: `Invalid URL: ${params.url}` }],
					details: { error: true },
					isError: true,
				};
			}
			if (parsed.protocol !== "http:" && parsed.protocol !== "https:") {
				return {
					content: [{ type: "text", text: `Unsupported URL protocol: ${parsed.protocol}` }],
					details: { error: true },
					isError: true,
				};
			}

			const maxChars = Math.max(500, Math.min(100_000, Math.floor(params.max_chars ?? DEFAULT_MAX_CHARS)));
			try {
				const resp = await fetch(parsed.toString(), {
					method: "GET",
					redirect: "follow",
					headers: {
						"User-Agent": "Attache/1.0",
						Accept: "text/markdown, text/plain, text/html;q=0.9, */*;q=0.1",
					},
					signal,
				});
				if (!resp.ok) {
					const body = await readBoundedText(resp, 4096);
					return {
						content: [{ type: "text", text: `Fetch failed (HTTP ${resp.status}): ${body.slice(0, 500)}` }],
						details: { status: resp.status, url: resp.url },
						isError: true,
					};
				}

				const contentType = (resp.headers.get("content-type") ?? "").toLowerCase();
				const raw = await readBoundedText(resp, MAX_FETCH_BYTES);
				const cleaned = contentType.includes("text/html") || contentType.includes("application/xhtml")
					? htmlToCleanText(raw)
					: raw.trim();

				let output = cleaned;
				let truncated = false;
				if (output.length > maxChars) {
					output = `${output.slice(0, maxChars)}\n\n[Truncated at ${maxChars} characters]`;
					truncated = true;
				}
				return {
					content: [{ type: "text", text: output || "(empty response)" }],
					details: { status: resp.status, url: resp.url, contentType, truncated },
				};
			} catch (err) {
				const msg = err instanceof Error ? err.message : String(err);
				return {
					content: [{ type: "text", text: `Web fetch error: ${msg}` }],
					details: { error: true },
					isError: true,
				};
			}
		},
	});
}
