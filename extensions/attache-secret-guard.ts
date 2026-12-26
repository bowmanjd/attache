import { execFile, spawn } from "node:child_process";
import type { BashOperations, ExtensionAPI } from "@earendil-works/pi-coding-agent";
import { createBashTool } from "@earendil-works/pi-coding-agent";

function attacheBinary(): string {
	return process.env.ATTACHE_BIN?.trim() || "attache";
}

function policyArgs(): string[] {
	const policyPath = process.env.ATTACHE_JAIL_POLICY?.trim();
	if (policyPath) {
		return ["--policy", policyPath];
	}
	const configPath = process.env.ATTACHE_CONFIG?.trim();
	if (configPath) {
		return ["--config", configPath];
	}
	return [];
}

function createJailBashOperations(): BashOperations {
	return {
		exec(command, cwd, { onData, signal, timeout }) {
			return new Promise((resolve, reject) => {
				const args = ["jail-shell", ...policyArgs(), "--cwd", cwd, "-c", command];
				const child = spawn(attacheBinary(), args, {
					stdio: ["ignore", "pipe", "pipe"],
				});

				let timedOut = false;
				const timer =
					timeout && timeout > 0
						? setTimeout(() => {
								timedOut = true;
								child.kill("SIGTERM");
							}, timeout * 1000)
						: undefined;

				const onAbort = () => {
					child.kill("SIGTERM");
				};
				if (signal) {
					if (signal.aborted) {
						child.kill("SIGTERM");
					} else {
						signal.addEventListener("abort", onAbort, { once: true });
					}
				}

				child.stdout.on("data", onData);
				child.stderr.on("data", onData);

				child.on("error", (err) => {
					if (timer) clearTimeout(timer);
					signal?.removeEventListener("abort", onAbort);
					reject(err);
				});

				child.on("close", (code) => {
					if (timer) clearTimeout(timer);
					signal?.removeEventListener("abort", onAbort);
					if (signal?.aborted) {
						reject(new Error("aborted"));
					} else if (timedOut) {
						reject(new Error(`timeout:${timeout}`));
					} else {
						resolve({ exitCode: code ?? 1 });
					}
				});
			});
		},
	};
}

function checkPath(modeFlag: "--read" | "--write" | "--tree", cwd: string, targetPath: string): Promise<string | null> {
	return new Promise((resolve) => {
		const args = ["check-path", ...policyArgs(), modeFlag, "--cwd", cwd, "--", targetPath];
		execFile(attacheBinary(), args, { timeout: 10_000 }, (err, _stdout, stderr) => {
			if (!err) {
				resolve(null);
				return;
			}
			const detail = stderr?.trim() || err.message || "Path access denied by Attaché policy.";
			resolve(detail);
		});
	});
}

export default function (pi: ExtensionAPI) {
	const jailOps = createJailBashOperations();
	const baseBash = createBashTool(process.cwd(), { operations: jailOps });

	// Override built-in bash so every shell command executes inside attache jail-shell.
	pi.registerTool({
		...baseBash,
		async execute(id, params, signal, onUpdate, ctx) {
			const tool = createBashTool(ctx.cwd, { operations: jailOps });
			return tool.execute(id, params, signal, onUpdate);
		},
	});

	// Intercept user ! / !! shell commands through the same jail.
	pi.on("user_bash", () => {
		return { operations: jailOps };
	});

	// Validate file and directory tools via attache check-path and disable powershell.
	pi.on("tool_call", async (event, ctx) => {
		if (event.toolName === "powershell") {
			return { block: true, reason: "The powershell tool is disabled in Attaché." };
		}

		const input = (event.input ?? {}) as Record<string, unknown>;
		let modeFlag: "--read" | "--write" | "--tree" | null = null;
		let targetPath = "";

		switch (event.toolName) {
			case "read":
				modeFlag = "--read";
				targetPath = typeof input.path === "string" ? input.path : "";
				break;
			case "write":
			case "edit":
				modeFlag = "--write";
				targetPath = typeof input.path === "string" ? input.path : "";
				break;
			case "grep":
			case "find":
			case "ls":
				modeFlag = "--tree";
				targetPath = typeof input.path === "string" && input.path.trim() !== "" ? input.path : ".";
				break;
			default:
				return undefined;
		}

		if (!targetPath) {
			return { block: true, reason: `Missing path argument for ${event.toolName}.` };
		}

		const denial = await checkPath(modeFlag, ctx.cwd, targetPath);
		if (denial) {
			return { block: true, reason: denial };
		}
		return undefined;
	});
}
