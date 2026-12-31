/**
 * The `/gs` command surface. PRD §6.6.1.
 *
 * One command with subcommands, not twelve commands. Slash commands are cheap
 * in pi but each one costs the user a name to remember; `/gs play` and
 * `/gs status` are the same muscle memory.
 */

import type { ExtensionAPI, ExtensionCommandContext } from "@earendil-works/pi-coding-agent";
import { captureFrame } from "./capture.ts";
import { appendBinding } from "./binding.ts";
import { describeFailure, statusText } from "./attach.ts";
import { gameIdentity } from "./identity.ts";
import { rehydrateLedger } from "./ledger.ts";
import { startHistory, stopHistory } from "./history.ts";
import { formatSize, type Binding, type CaptureMode, type SidekickState } from "./state.ts";
import {
	displayFor,
	filterWindows,
	formatWindowChoice,
	isPickableWindow,
	listWindows,
	probeCaptureSupport,
	resolveDisplays,
	sortWindows,
	type WindowInfo,
} from "./windowinfo.ts";

const HELP = [
	"Gamer Sidekick — brings the game you are playing into your conversation.",
	"",
	"  /gs play [exe]      bind a window to capture",
	"  /gs status          what is bound, and what has been captured",
	"  /gs frames          frames captured in this conversation",
	"  /gs auto [on|off]   on: it looks when the answer needs the screen (default)",
	"                       off: every message carries a frame",
	"  /gs history on|off  keep up to 60 recent frames in RAM (default off)",
	"  /gs display <n>     look for the window on display <n>",
	"  /gs setup           check that window capture works on this machine",
	"  /gs unbind          stop capturing",
	"  /gs help            this list",
	"",
	"A binding lives in one conversation, so a new one needs its own /gs play.",
	"By default nothing is photographed until the answer needs the screen.",
	"Each frame costs about 150 KB of session file and ~600 image tokens.",
].join("\n");

/** How the two modes read on a status line and in a notification. */
const MODE_LABEL = {
	auto: "on request only",
	always: "every message",
} satisfies Record<CaptureMode, string>;

export function registerCommands(pi: ExtensionAPI, state: SidekickState): void {
	pi.registerCommand("gs", {
		description: "Gamer Sidekick — brings the game you are playing into your conversation",
		getArgumentCompletions(prefix) {
			const subs = [
				"play", "status", "frames", "auto", "history", "display", "setup", "unbind", "help",
			];
			const hits = subs.filter((s) => s.startsWith(prefix));
			if (hits.length === 0) return null;
			return hits.map((value) => ({ value, label: value }));
		},

		async handler(args: string, ctx: ExtensionCommandContext) {
			// The startup probe compiles and queries the Win32 shim. Without this
			// await a command typed immediately after launch reports the package
			// as switched off when it is only still starting up.
			await state.ready;

			// `/gs frames` and `/gs status` describe the conversation, so make
			// them read it rather than this process's memory — otherwise they
			// report zero in a resumed conversation that is full of frames.
			rehydrateLedger(state, ctx.sessionManager.getEntries?.());

			const [sub = "help", ...rest] = args.trim().split(/\s+/);
			const arg = rest.join(" ");

			// Whatever the subcommand did, the status line has to end up telling
			// the truth. It is the only persistent indicator this package has, and
			// nothing refreshes it between commands — so a `/gs play` that
			// succeeded would otherwise keep rendering "no game bound" until the
			// next turn ended, which reads as a failure.
			// `/gs play` sets it on the post-switch context itself; this covers
			// every other subcommand.
			try {
				await runSubcommand(state, sub, arg, ctx);
			} finally {
				ctx.ui.setStatus("gamer-sidekick", statusText(state));
			}
		},
	});
}

async function runSubcommand(
	state: SidekickState,
	sub: string,
	arg: string,
	ctx: ExtensionCommandContext,
): Promise<void> {
	switch (sub) {
		case "help":
		case "":
			ctx.ui.notify(HELP, "info");
			return;
		case "status":
			return cmdStatus(state, ctx);
		case "setup":
			return cmdSetup(state, ctx);
		case "play":
			return cmdPlay(state, arg, ctx);
		case "unbind":
			return cmdUnbind(state, ctx);
		case "frames":
			return cmdFrames(state, ctx);
		case "auto":
			return cmdMode(state, arg, ctx);
		case "history":
			return cmdHistory(state, arg, ctx);
		case "display":
			return cmdDisplay(state, arg, ctx);
		default:
			ctx.ui.notify(`Unknown subcommand "${sub}". Try /gs help`, "warning");
	}
}

// ---------------------------------------------------------------------------
// /gs status, /gs frames, /gs setup
// ---------------------------------------------------------------------------

function cmdStatus(state: SidekickState, ctx: ExtensionCommandContext): void {
	if (!state.available) {
		ctx.ui.notify(`Gamer Sidekick is off: ${state.disabledReason ?? "still starting up"}`, "error");
		return;
	}
	if (!state.binding) {
		ctx.ui.notify("No game bound. Run /gs play to pick a window.", "info");
		return;
	}

	const b = state.binding;
	const lines = [
		`game      ${b.identity.exe}  (${b.title})`,
		`exe       ${b.identity.ownerPath}`,
		`window    ${formatSize({ width: b.bounds.width, height: b.bounds.height })} at (${b.bounds.x}, ${b.bounds.y})  hwnd ${b.hwnd}`,
		`display   ${b.displayOverride ?? b.display?.index ?? "?"}${b.display ? `  ${b.display.width}x${b.display.height} at (${b.display.x},${b.display.y})` : ""}`,
		`bound     ${new Date(b.boundAt).toLocaleString()}`,
		`frames    ${state.framesCaptured} in this conversation · ${state.framesAttached} attached this run · ${state.framesDropped} dropped this run`,
		`capture   ${MODE_LABEL[state.captureMode]}`,
	];
	if (state.lastError) lines.push(`last err  ${state.lastError}`);
	ctx.ui.notify(lines.join("\n"), state.bindingStale ? "warning" : "info");
}

/**
 * `/gs auto [on|off]` — who decides when a frame is taken.
 *
 * The toggle is about the decision, not about capture. `on` is the default and
 * hands the decision to the model: it calls `game_frame` when the answer
 * depends on the screen, and turns that do not cost nothing. `off` removes the
 * decision and sends a frame with every message, needed or not — the A2
 * behaviour, kept for anyone who would rather not depend on the model reaching
 * for the tool.
 *
 * This started as a boolean behind a single `/gs auto on|off` with the two
 * meanings swapped, which is the kind of thing that sounds fine until you try
 * to explain it to somebody: `auto on` promising an automatic decision while
 * in fact forcing a frame onto every message.
 */
function cmdHistory(state: SidekickState, arg: string, ctx: ExtensionCommandContext): void {
	const want = arg.trim().toLowerCase();
	if (want !== "on" && want !== "off") {
		ctx.ui.notify(`Rolling history is ${state.historyEnabled ? "on" : "off"}. Usage: /gs history on|off`, "info");
		return;
	}
	if (want === "off") {
		stopHistory(state);
		ctx.ui.notify("Rolling frame history is off; sampled frames were discarded.", "info");
		return;
	}
	if (!state.binding) {
		ctx.ui.notify("Bind a game window first with /gs play.", "warning");
		return;
	}
	startHistory(state);
	ctx.ui.notify("Rolling frame history is on: up to 60 recent frames are kept in RAM and only a few are returned by game_frame.", "info");
}

function cmdMode(state: SidekickState, arg: string, ctx: ExtensionCommandContext): void {
	const want = arg.trim().toLowerCase();
	if (want !== "on" && want !== "off") {
		ctx.ui.notify(`Capturing ${MODE_LABEL[state.captureMode]}. Usage: /gs auto on|off`, "info");
		return;
	}

	state.captureMode = want === "on" ? "auto" : "always";
	ctx.ui.notify(
		want === "on"
			? "It will look when the answer needs the screen. Messages that do not will cost nothing."
			: "Every message will carry a frame of the game window. That is ~150 KB of session file and ~600 image tokens per message.",
		"info",
	);
}

async function cmdSetup(state: SidekickState, ctx: ExtensionCommandContext): Promise<void> {
	const checks: string[] = [];
	checks.push(state.available ? "✓ package loaded" : `✗ ${state.disabledReason}`);

	const probe = await probeCaptureSupport();
	checks.push(probe.ok ? `✓ window enumeration: ${probe.detail}` : `✗ window enumeration: ${probe.detail}`);

	const displays = await resolveDisplays();
	checks.push(
		displays
			? `✓ displays: ${displays.displays.map((d) => `${d.index} (${d.width}x${d.height}@${d.x},${d.y})`).join(", ")}`
			: "⚠ display geometry unavailable — /gs display will be needed",
	);

	if (state.binding) {
		const outcome = await captureFrame(state);
		checks.push(
			outcome.ok
				? `✓ capture works (${outcome.frame.record.width}x${outcome.frame.record.height}, ${(outcome.frame.record.bytes / 1024) | 0}KB, ${outcome.elapsedMs}ms)`
				: `✗ capture failed: ${describeFailure(outcome.failure)}`,
		);
	} else {
		checks.push("· no window bound yet — run /gs play");
	}

	ctx.ui.notify(checks.join("\n"), state.available && probe.ok ? "info" : "error");
}

function cmdFrames(state: SidekickState, ctx: ExtensionCommandContext): void {
	// Reads the ledger, not `state.frames`: the ledger is metadata only and is
	// rebuilt from the conversation on resume, so this lists frames the player
	// actually has even after a restart. `state.frames` is pruned to 8 and
	// would under-report.
	if (state.frameLog.length === 0) {
		ctx.ui.notify("No frames in this conversation yet. Send a message while a game is bound.", "info");
		return;
	}
	const rows = state.frameLog
		.slice(-10)
		.map((r) => `#${String(r.id).padStart(3, "0")}  ${r.exe}  ${r.width}x${r.height}  ${(r.bytes / 1024).toFixed(0)}KB  ~${r.imageTokens}tok  ${new Date(r.timestamp).toLocaleTimeString()}  ${r.hash}`);
	const older = state.frameLog.length > 10 ? `\n…and ${state.frameLog.length - 10} earlier.` : "";
	ctx.ui.notify(`Frames in this conversation (${state.frameLog.length}):\n${rows.join("\n")}${older}`, "info");
}

// ---------------------------------------------------------------------------
// /gs play — the binding flow (PRD §6.1)
// ---------------------------------------------------------------------------

async function pickWindow(query: string, ctx: ExtensionCommandContext): Promise<WindowInfo | null> {
	const allWindows = await listWindows();
	const windows = allWindows.filter(isPickableWindow);
	if (windows.length === 0) {
		ctx.ui.notify("No capturable windows found. Run /gs setup to diagnose.", "error");
		return null;
	}

	const ordered = sortWindows(filterWindows(windows, query), query);
	// A single match means the user already told us what they meant; do not make
	// them click it again.
	let chosen = ordered[0] as WindowInfo;
	if (ordered.length > 1) {
		const labels = ordered.map(formatWindowChoice);
		const picked = await ctx.ui.select(
			"Which game window?",
			labels,
			// Without a timeout a driver that cannot render the picker (RPC mode,
			// or an IDE integration) waits forever. The default is "nothing picked".
			{ timeout: 180_000 },
		);
		if (!picked) return null;
		const index = labels.indexOf(picked);
		chosen = ordered[index] ?? chosen;
	}
	return chosen;
}

async function resolveBindingDisplay(bounds: WindowInfo["bounds"], ctx: ExtensionCommandContext) {
	const resolved = await resolveDisplays();
	if (!resolved) {
		ctx.ui.notify("Could not resolve display geometry — capture may be misaligned. /gs display can force one.", "warning");
		return null;
	}
	if (resolved.warning) ctx.ui.notify(resolved.warning, "warning");
	return displayFor(resolved.displays, bounds);
}

async function cmdPlay(state: SidekickState, query: string, ctx: ExtensionCommandContext): Promise<void> {
	if (!state.available) {
		ctx.ui.notify(`Gamer Sidekick is off: ${state.disabledReason ?? "still starting up"}`, "error");
		return;
	}

	const chosen = await pickWindow(query, ctx);
	if (!chosen) return;

	const display = await resolveBindingDisplay(chosen.bounds, ctx);
	const identity = gameIdentity(chosen.owner?.path || chosen.owner?.name || chosen.title);

	const binding: Binding = {
		hwnd: chosen.id,
		identity,
		title: chosen.title.trim(),
		bounds: chosen.bounds,
		display: display ?? null,
		boundAt: new Date().toISOString(),
		displayOverride: state.binding?.displayOverride ?? null,
	};

	const resumeHistory = state.historyEnabled;
	if (resumeHistory) stopHistory(state);
	state.binding = binding;
	state.bindingStale = false;
	if (resumeHistory) startHistory(state);

	const displayNote = display ? `display ${display.index}` : "display unknown";
	const stored = {
		exe: identity.exe,
		slug: identity.slug,
		title: binding.title,
		boundAt: binding.boundAt,
	};

	if (!appendBinding(ctx, stored)) {
		// No mutable session manager on this context. Binding works for this
		// session only; say so rather than let it look durable.
		ctx.ui.notify(`Bound for this session only — this pi build will not persist it.`, "warning");
	}
	// The status line is the only persistent indicator this package has, and
	// nothing else refreshes it until a turn ends. Without this it keeps
	// saying "no game bound" right through a bind that succeeded — which reads
	// as a failure and sends the player looking for a second one.
	ctx.ui.setStatus("gamer-sidekick", statusText(state));
	ctx.ui.notify(
		`Capturing ${identity.exe} — "${binding.title}" ${formatSize({ width: binding.bounds.width, height: binding.bounds.height })} on ${displayNote}. Ask a question and the frame comes with it.`,
		"info",
	);
}

// ---------------------------------------------------------------------------
// /gs unbind, display
// ---------------------------------------------------------------------------

function cmdUnbind(state: SidekickState, ctx: ExtensionCommandContext): void {
	if (!state.binding) {
		ctx.ui.notify("Nothing is bound.", "info");
		return;
	}
	const name = state.binding.identity.exe;
	stopHistory(state);
	state.binding = null;
	state.bindingStale = false;
	ctx.ui.notify(`Stopped capturing ${name}.`, "info");
}

function cmdDisplay(state: SidekickState, arg: string, ctx: ExtensionCommandContext): void {
	if (!state.binding) {
		ctx.ui.notify("Bind a window first with /gs play.", "warning");
		return;
	}
	const n = Number.parseInt(arg.trim(), 10);
	if (Number.isNaN(n) || n < 0) {
		const current = state.binding.displayOverride ?? state.binding.display?.index;
		ctx.ui.notify(`Capturing display ${current ?? "?"}. Usage: /gs display <n>`, "info");
		return;
	}
	state.binding.displayOverride = n;
	ctx.ui.notify(`Capturing display ${n}.`, "info");
}
