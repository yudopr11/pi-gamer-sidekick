/**
 * Live probe for amendment A3: capture happens when the model asks, not on
 * every message. Not part of the package.
 */

import { mkdirSync, readFileSync, rmSync, statSync } from "node:fs";
import { homedir } from "node:os";
import { join } from "node:path";

import { bootAndBind, findJsonlFiles, out, parseJson, startRpc } from "./rpc-helper.ts";

const LAUNCHER = process.env.PI_LAUNCHER ?? join(homedir(), ".pi/agent/bin/pi-launcher.js");
const GAME = process.env.GS_GAME ?? "sora_2nd";

const ROOT = process.cwd();
const SESSIONS = join(ROOT, ".scratch/probe-ondemand");
const ARGS = [
	"--mode", "rpc",
	"--session-dir", SESSIONS,
	"--no-extensions",
	"-e", join(ROOT, "extensions/index.ts"),
	"--prompt-template", join(ROOT, "prompts"),
	"--skill", join(ROOT, "skills/gaming-companion"),
];

const QUESTIONS = [
	{ q: "In this game, what are the three basic arts and what is each one for?", needs: "game knowledge" },
	{ q: "How do I beat the second boss?", needs: "strategy" },
	{ q: "What just happened on my screen?", needs: "the screen" },
];

rmSync(SESSIONS, { recursive: true, force: true });
mkdirSync(SESSIONS, { recursive: true });

const before = findJsonlFiles(SESSIONS);
const client = startRpc(LAUNCHER, ARGS, GAME);

const play = await bootAndBind(client, GAME);
out(`/gs play ${GAME} -> ${(play.data as { disposition?: string } | undefined)?.disposition ?? String(play.success)}\n`);

for (const [i, { q, needs }] of QUESTIONS.entries()) {
	out(`  auto  [${i + 1}] ${needs.padEnd(14)} ${q}`);
	const answered = await client.ask(q);
	if (!answered) out("      (timed out waiting for the turn to finish)");
}

out("\n/gs auto off — the same questions again");
await client.send({ type: "prompt", message: "/gs auto off" });
await new Promise((r) => setTimeout(r, 800));
for (const [i, { q }] of QUESTIONS.entries()) {
	out(`  every [${i + 1}] ${q}`);
	const answered = await client.ask(q);
	if (!answered) out("      (timed out waiting for the turn to finish)");
}

const file = [...findJsonlFiles(SESSIONS)]
	.filter((f) => !before.has(f))
	.sort((a, b) => statSync(b).mtimeMs - statSync(a).mtimeMs)[0];
client.kill();

if (!file) {
	out("\nno new session file — cannot verify what was persisted");
	process.exit(1);
}

let autoCaptures = 0;
let toolCaptures = 0;
let autoMessages = 0;
let toolResults = 0;

const lines = readFileSync(file, "utf8")
	.split("\n")
	.filter((l) => l.trim());
let switchAt = lines.findIndex((l) => l.includes("/gs auto off"));
if (switchAt === -1) switchAt = lines.length;

for (const [index, line] of lines.entries()) {
	const entry = parseJson<{
		type: string;
		customType?: string;
		data?: { reason?: string };
		message?: { role?: string };
	}>(line);
	if (!entry) continue;
	const duringAuto = index < switchAt;
	if (entry.customType === "gamer_sidekick_frame" && duringAuto) {
		if (entry.data?.reason === "prompt") autoCaptures++;
		else toolCaptures++;
	}
	if (entry.type === "custom_message" && entry.customType === "gamer_sidekick_frame") autoMessages++;
	if (entry.type === "message" && entry.message?.role === "toolResult") toolResults++;
}

const kb = (n: number) => `${(n / 1024).toFixed(0)} KB`;
out(`\nsession file        : ${kb(statSync(file).size)}`);
out(`questions asked     : ${QUESTIONS.length} in each mode`);
out(`tool results        : ${toolResults}`);
out(`frames via the tool : ${toolCaptures}   (reason: "tool")`);
out(`frames as messages  : ${autoMessages}   (reason: "prompt" — the /gs auto off path)`);
out(`status              : ${[...new Set(client.statuses)].slice(-1)[0] ?? "(none)"}`);

const ok = autoCaptures === 0 && autoMessages === QUESTIONS.length;
out(
	`\n${ok ? "PASS" : "FAIL"} — auto: ${autoCaptures} frames attached automatically (want 0); ` +
		`auto off: ${autoMessages} of ${QUESTIONS.length} messages framed (want ${QUESTIONS.length}).`,
);
if (toolCaptures === 0) {
	out("NOTE the model never called game_frame. That is the known cost of A3 — /gs auto off is the fallback.");
}
process.exit(ok ? 0 : 1);
