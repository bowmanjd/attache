import type { ExtensionAPI } from "@earendil-works/pi-coding-agent";
import { Type } from "typebox";

const IMAGE_OMITTED_NOTICE = "[Image omitted because the current model cannot read images]";

interface BootstrapModel {
	id: string;
	name?: string;
	reasoning?: boolean;
	input?: string[];
	context_window?: number;
	max_tokens?: number;
	provider_thinking_map?: Record<string, string>;
	compat?: Record<string, unknown>;
}

interface BootstrapProvider {
	id: string;
	name?: string;
	base_url?: string;
	api_key?: string;
	api?: string;
	auth_header?: boolean;
	headers?: Record<string, string>;
	compat?: Record<string, unknown>;
	models?: BootstrapModel[];
}

interface BootstrapPayload {
	smart_proxy_configured?: boolean;
	shared_model_alias?: string;
	shared_provider?: string;
	shared_model_id?: string;
	shared_supports_images?: boolean;
	providers?: BootstrapProvider[];
}

interface SwitchModelResponse {
	kind?: string;
	model?: string;
	display_name?: string;
	provider?: string;
	model_id?: string;
	thinking_level?: string;
	agent_thinking_level?: string;
	apply_in_agent?: boolean;
	delayed?: boolean;
	delay_ms?: number;
	switching?: boolean;
	supports_images?: boolean;
	message?: string;
}

function internalBaseURL(): string {
	return (process.env.ATTACHE_INTERNAL_URL ?? "").trim().replace(/\/+$/, "");
}

function agentToken(): string {
	return (process.env.ATTACHE_AGENT_TOKEN ?? "").trim();
}

async function fetchBootstrap(signal?: AbortSignal): Promise<BootstrapPayload | null> {
	const base = internalBaseURL();
	const token = agentToken();
	if (!base || !token) {
		return null;
	}
	try {
		const resp = await fetch(`${base}/internal/agent/bootstrap`, {
			method: "GET",
			headers: {
				Accept: "application/json",
				Authorization: `Bearer ${token}`,
			},
			signal,
		});
		if (!resp.ok) {
			return null;
		}
		return (await resp.json()) as BootstrapPayload;
	} catch {
		return null;
	}
}

export default async function (pi: ExtensionAPI) {
	let smartProxyConfigured = false;
	let sharedModelAlias = "";
	let sharedProvider = "";
	let sharedModelId = "smart";
	let sharedSupportsImages = true;

	const applyBootstrapState = (boot: BootstrapPayload | null) => {
		if (!boot) return;
		if (typeof boot.smart_proxy_configured === "boolean") {
			smartProxyConfigured = boot.smart_proxy_configured;
		}
		if (boot.shared_model_alias) {
			sharedModelAlias = boot.shared_model_alias;
		}
		if (boot.shared_provider) {
			sharedProvider = boot.shared_provider;
		}
		if (boot.shared_model_id) {
			sharedModelId = boot.shared_model_id;
		}
		if (typeof boot.shared_supports_images === "boolean") {
			sharedSupportsImages = boot.shared_supports_images;
		}
	};

	const registerProviders = (boot: BootstrapPayload | null) => {
		if (!boot?.providers) return;
		for (const prov of boot.providers) {
			if (!prov.id) continue;
			const cfg: Record<string, unknown> = {};
			if (prov.name) cfg.name = prov.name;
			if (prov.base_url) cfg.baseUrl = prov.base_url;
			if (prov.api_key) cfg.apiKey = prov.api_key;
			if (prov.api) cfg.api = prov.api;
			if (prov.auth_header) cfg.authHeader = prov.auth_header;
			if (prov.headers && Object.keys(prov.headers).length > 0) cfg.headers = prov.headers;
			if (prov.compat && Object.keys(prov.compat).length > 0) cfg.compat = prov.compat;
			if (prov.models && prov.models.length > 0) {
				cfg.models = prov.models.map((m) => {
					const entry: Record<string, unknown> = {
						type: "chat",
						id: m.id,
						name: m.name || m.id,
						reasoning: Boolean(m.reasoning),
						input: m.input && m.input.length > 0 ? m.input : ["text"],
						cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0 },
						contextWindow: m.context_window && m.context_window > 0 ? m.context_window : 128000,
						maxTokens: m.max_tokens && m.max_tokens > 0 ? m.max_tokens : 16384,
					};
					if (m.provider_thinking_map && Object.keys(m.provider_thinking_map).length > 0) {
						entry.thinkingLevelMap = m.provider_thinking_map;
					}
					if (m.compat && Object.keys(m.compat).length > 0) {
						entry.compat = m.compat;
					}
					return entry;
				});
			}
			pi.registerProvider(prov.id, cfg as Parameters<ExtensionAPI["registerProvider"]>[1]);
		}
	};

	// Async startup fetch completes before session_start so Member models.json overrides compose cleanly on top.
	const initialBootstrap = await fetchBootstrap();
	applyBootstrapState(initialBootstrap);
	registerProviders(initialBootstrap);

	pi.registerTool({
		name: "switch_model",
		label: "Switch Model",
		description:
			"Switch the active model or thinking level. Invoke this tool only when a user explicitly asks to switch models or adjust thinking depth; you may suggest switching in conversation without calling this tool.",
		parameters: Type.Object({
			model: Type.String({
				description: "Model alias, display name, spoken synonym, or 'shared' to follow the household Shared Model.",
			}),
			thinking: Type.Optional(
				Type.Union(["off", "minimal", "low", "medium", "high", "xhigh", "max"].map((level) => Type.Literal(level)), {
					description: "Optional thinking level. Most thinking models support off, low, medium, and high.",
				}),
			),
			force: Type.Optional(
				Type.Boolean({
					description: "Set true only after the user explicitly confirms interrupting a busy Shared Model.",
				}),
			),
		}),
		async execute(_toolCallId, params, signal, _onUpdate, ctx) {
			const base = internalBaseURL();
			const token = agentToken();
			if (!base || !token) {
				return {
					content: [{ type: "text" as const, text: "Model switching is unavailable: gateway callback environment is not set." }],
					details: { error: true },
					isError: true,
				};
			}

			try {
				const resp = await fetch(`${base}/internal/agent/switch-model`, {
					method: "POST",
					headers: {
						"Content-Type": "application/json",
						Accept: "application/json",
						Authorization: `Bearer ${token}`,
					},
					body: JSON.stringify({
						model: params.model,
						thinking: params.thinking,
						force: Boolean(params.force),
					}),
					signal,
				});

				const rawText = await resp.text();
				let parsed: Record<string, unknown> = {};
				try {
					parsed = JSON.parse(rawText) as Record<string, unknown>;
				} catch {
					// Keep empty object if body is not JSON.
				}

				if (resp.status === 409) {
					const errObj = parsed.error as { code?: string; message?: string } | undefined;
					if (errObj?.code === "shared_model_busy") {
						return {
							content: [
								{
									type: "text" as const,
									text: "The current model is busy. Switching now will interrupt it. Ask the user to confirm before calling switch_model again with force: true.",
								},
							],
							details: { code: "shared_model_busy" },
						};
					}
					return {
						content: [{ type: "text" as const, text: errObj?.message || rawText || "Model switch conflict." }],
						details: { error: true, status: resp.status },
						isError: true,
					};
				}

				if (!resp.ok) {
					const errObj = parsed.error as { message?: string } | undefined;
					return {
						content: [{ type: "text" as const, text: errObj?.message || `Model switch failed (HTTP ${resp.status}).` }],
						details: { error: true, status: resp.status },
						isError: true,
					};
				}

				const data = parsed as SwitchModelResponse;
				if (data.kind === "shared" && typeof data.supports_images === "boolean") {
					sharedSupportsImages = data.supports_images;
				}

				if (data.apply_in_agent) {
					// The thinking levels registered for the Shared Model are those of the previous one.
					if (data.kind === "shared" && !data.delayed) {
						const fresh = await fetchBootstrap(signal);
						applyBootstrapState(fresh);
						registerProviders(fresh);
					}
					if (data.provider && data.model_id && ctx?.modelRegistry) {
						const target = ctx.modelRegistry.find(data.provider, data.model_id);
						if (target) {
							const switched = await pi.setModel(target);
							if (!switched) {
								return {
									content: [
										{
											type: "text" as const,
											text: `Could not switch to ${data.provider}/${data.model_id}: authentication is not configured for that provider.`,
										},
									],
									details: { error: true },
									isError: true,
								};
							}
						}
					}
					if (data.agent_thinking_level) {
						pi.setThinkingLevel(data.agent_thinking_level as Parameters<ExtensionAPI["setThinkingLevel"]>[0]);
					}
				}

				return {
					content: [{ type: "text" as const, text: data.message || `Switched model to ${data.display_name || params.model}.` }],
					details: data as unknown as Record<string, unknown>,
				};
			} catch (err) {
				return {
					content: [{ type: "text" as const, text: `Model switch failed: ${err instanceof Error ? err.message : String(err)}` }],
					details: { error: true },
					isError: true,
				};
			}
		},
	});

	const emitModelStatus = (
		ctx: { ui?: { setStatus?: (key: string, text: string | undefined) => void } },
		provider: string,
		modelId: string,
		thinkingLevel: string,
	) => {
		if (!ctx?.ui?.setStatus) return;
		ctx.ui.setStatus(
			"attache-model",
			JSON.stringify({
				provider,
				modelId,
				thinkingLevel,
			}),
		);
	};

	pi.on("model_select", async (event, ctx) => {
		if (!event.model) return;
		emitModelStatus(ctx, event.model.provider, event.model.id, pi.getThinkingLevel());
	});

	pi.on("thinking_level_select", async (event, ctx) => {
		if (!ctx.model) return;
		emitModelStatus(ctx, ctx.model.provider, ctx.model.id, event.level);
	});

	// Non-destructively omit earlier image blocks when the active Shared Model is text-only,
	// preserving original images in pi's JSONL file so they return on vision-capable models.
	pi.on("context", async (event, ctx) => {
		const activeModel = ctx.model;
		const usingSharedAlias =
			Boolean(activeModel) &&
			(activeModel!.id === "smart" ||
				(smartProxyConfigured &&
					activeModel!.id === sharedModelId &&
					(!sharedProvider || activeModel!.provider === sharedProvider)));

		let supportsImages = true;
		if (usingSharedAlias) {
			const prevAlias = sharedModelAlias;
			const fresh = await fetchBootstrap(ctx.signal);
			applyBootstrapState(fresh);
			if (fresh && fresh.shared_model_alias && fresh.shared_model_alias !== prevAlias) {
				registerProviders(fresh);
				const targetProvider = fresh.shared_provider || sharedProvider || activeModel?.provider || "";
				const targetModelId = fresh.shared_model_id || sharedModelId || "smart";
				if (targetProvider && targetModelId && ctx?.modelRegistry) {
					const updated = ctx.modelRegistry.find(targetProvider, targetModelId);
					if (updated) {
						await pi.setModel(updated);
					}
				}
			}
			supportsImages = sharedSupportsImages;
		} else if (activeModel && Array.isArray(activeModel.input)) {
			supportsImages = activeModel.input.includes("image");
		}

		if (supportsImages) {
			return undefined;
		}

		let changed = false;
		const rewritten = event.messages.map((msg) => {
			if (!msg || !Array.isArray(msg.content)) {
				return msg;
			}
			let msgHasImage = false;
			for (const block of msg.content) {
				if (block && typeof block === "object" && (block as { type?: string }).type === "image") {
					msgHasImage = true;
					break;
				}
			}
			if (!msgHasImage) {
				return msg;
			}
			changed = true;
			const newContent = msg.content.map((block) => {
				if (block && typeof block === "object" && (block as { type?: string }).type === "image") {
					return { type: "text" as const, text: IMAGE_OMITTED_NOTICE };
				}
				return block;
			});
			return { ...msg, content: newContent };
		});

		if (!changed) {
			return undefined;
		}
		return { messages: rewritten };
	});
}
