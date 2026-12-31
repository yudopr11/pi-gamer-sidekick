/**
 * Does /resume bring the frame back? Not part of the package.
 *
 * Binds the game, asks a question so a frame lands, drops the process, resumes
 * the same session file, then asks something only the frame can answer.
 */

import { existsSync, mkdirSync, readdirSync, readFileSync, rmSync, statSync, writeFileSync } from "node:fs";
import { homedir } from "node:os";
import { join } from "node:path";

import { extractAssistantText, out, startRpc, type RpcEvent } from "./rpc-helper.ts";

const LAUNCHER = process.env.PI_LAUNCHER ?? join(homedir(), ".pi", "agent", "bin", "pi-launcher.js");
if (!existsSync(LAUNCHER)) {
	out(`Cannot find pi's launcher at ${LAUNCHER}. Set PI_LAUNCHER to its path.`);
	process.exit(1);
}

const GAME = process.env.GS_GAME ?? "sora_2nd";
const DIR = ".scratch/probe-resume";
const SESSION_DIR = join(DIR, "sessions");
rmSync(DIR, { recursive: true, force: true });
mkdirSync(SESSION_DIR, { recursive: true });

function imageCount(messages: unknown): number {
	let count = 0;
	for (const m of (messages as { content?: unknown }[]) ?? []) {
		if (!Array.isArray(m?.content)) continue;
		for (const c of m.content) {
			if ((c as { type?: string })?.type === "image") count++;
		}
	}
	return count;
}

function formatSwitchStatus(success: boolean | undefined): string {
	if (success === true) return "ok";
	if (success === false) return "refused";
	return "?";
}

const rpcArgs = ["--mode", "rpc", "--session-dir", SESSION_DIR];

const first = startRpc(LAUNCHER, rpcArgs, GAME);
await first.send({ type: "get_state" });
await new Promise((r) => setTimeout(r, 1200));
await first.send({ type: "prompt", message: `/gs play ${GAME}` });
await new Promise((r) => setTimeout(r, 3000));
await first.ask("describe exactly what is on my screen, and name the game.", 90);
const answer1 = extractAssistantText(first.events);
first.kill();
await new Promise((r) => setTimeout(r, 800));

const files = readdirSync(SESSION_DIR)
	.filter((f) => f.endsWith(".jsonl"))
	.map((f) => join(SESSION_DIR, f))
	.sort((a, b) => statSync(b).mtimeMs - statSync(a).mtimeMs);
const sessionFile = files[0] ?? "";
const raw = readFileSync(sessionFile, "utf8");
const imageLines = raw.split("\n").filter((l) => l.includes('"type":"image"'));
const customLines = raw.split("\n").filter((l) => l.includes("custom_message") && l.includes("gamer_sidekick_frame"));

out(`\nsession file        : ${sessionFile.split("\\").pop()}  (${(raw.length / 1024).toFixed(0)} KB)`);
out(`frames on disk      : ${customLines.length} custom_message entries, ${imageLines.length} image blocks`);
out(`answers the name?   : ${/trails|sky|sora/i.test(answer1) ? "yes — saw the frame" : "NO"}`);
out(`\n--- restarting pi on that exact file (this is /resume) ---`);

writeFileSync(join(DIR, "resume-prompt.txt"), "");
const second = startRpc(LAUNCHER, rpcArgs, GAME);
await second.send({ type: "get_state" });
await new Promise((r) => setTimeout(r, 1500));

const resumed = await second.send({ type: "switch_session", sessionPath: sessionFile });
await new Promise((r) => setTimeout(r, 2500));
const state = (await second.send({ type: "get_messages" })) as RpcEvent & { data: { messages?: unknown[] } };
const afterResume = imageCount(state.data?.messages);

const d1 = await second.send({ type: "prompt", message: "/gs frames" });
out(`disposition /gs frames : ${String(d1.data?.disposition)}`);
await new Promise((r) => setTimeout(r, 2500));
const d2 = await second.send({ type: "prompt", message: "/gs status" });
out(`disposition /gs status : ${String(d2.data?.disposition)}`);
await new Promise((r) => setTimeout(r, 2500));

await second.ask("still the same scene? name the game and what the party is doing.", 90);
const answer2 = extractAssistantText(second.events);
second.kill();

out(`switch_session      : ${formatSwitchStatus(resumed.success)}`);
out(`images in memory    : ${afterResume}`);
out(`model still sees it : ${/trails|sky|sora/i.test(answer2) ? "yes" : "NO"}`);
out(`\nstatus line after resume :`);
for (const s of [...new Set(second.statuses)]) out(`  ${s}`);
out(`/gs frames said          :`);
for (const n of second.notices) out(`  ${n.replace(/\n/g, "\n  ")}`);
out(`/gs status said          :`);
for (const n of second.notices.filter((x) => /frames\s+\d/.test(x))) out(`  ${n.replace(/\n/g, "\n  ")}`);
out(`\nanswer after resume :\n${answer2.slice(0, 500)}`);
