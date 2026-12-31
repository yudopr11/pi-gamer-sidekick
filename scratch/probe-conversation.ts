/**
 * Live probe for amendment A2: the frame is part of the normal conversation.
 *
 * Binds the running game, asks a question, then reads the session file back to
 * check what actually landed in the transcript. Not part of the package.
 */

import { mkdirSync, readFileSync, rmSync, statSync } from "node:fs";
import { homedir } from "node:os";
import { join } from "node:path";

import { buildFrameMessage } from "../extensions/attach.ts";
import { bootAndBind, findJsonlFiles, out, parseJson, startRpc } from "./rpc-helper.ts";

const LAUNCHER = join(homedir(), ".pi/agent/bin/pi-launcher.js");
const GAME = process.env.GS_GAME ?? "sora_2nd";

const SESSIONS = join(process.cwd(), ".scratch/probe-session");
rmSync(SESSIONS, { recursive: true, force: true });
mkdirSync(SESSIONS, { recursive: true });

function newestFile(before: Set<string>): string | null {
	const fresh = [...findJsonlFiles(SESSIONS)].filter((f) => !before.has(f));
	fresh.sort((a, b) => statSync(b).mtimeMs - statSync(a).mtimeMs);
	return fresh[0] ?? null;
}

const before = findJsonlFiles(SESSIONS);
const client = startRpc(LAUNCHER, ["--mode", "rpc", "--session-dir", SESSIONS], GAME);

const play = await bootAndBind(client, GAME);
out(`/gs play -> ${play.disposition ?? play.success}`);

await client.ask("what is on my screen right now?", 60);

const answered = client.events.some((e) => e.type === "message_end");
const file = newestFile(before);
client.kill();

out(`\nturn answered : ${answered ? "yes" : "NO"}`);
out(`status seen   : ${[...new Set(client.statuses)].slice(-2).join("  |  ")}`);

if (!file) {
	out("no new session file — cannot verify what was persisted");
	process.exit(1);
}

const raw = readFileSync(file, "utf8");
const kb = (n: number) => `${(n / 1024).toFixed(0)} KB`;
let frameBytes = 0;
let frameMsgs = 0;
for (const line of raw.split("\n")) {
	if (!line.trim()) continue;
	const entry = parseJson<{
		type: string;
		customType?: string;
		content?: { type: string; text?: string; data?: string }[];
		display?: boolean;
	}>(line);
	if (!entry || entry.type !== "custom_message") continue;
	frameBytes += Buffer.byteLength(line);
	frameMsgs++;
	out(`\nconversation entry  role=custom_message display=${entry.display}`);
	out(`  customType : ${entry.customType}`);
	for (const block of entry.content ?? []) {
		out(`  ${block.type.padEnd(6)} : ${block.type === "text" ? `${String(block.text).slice(0, 76)}…` : `${kb(block.data?.length ?? 0)} base64`}`);
	}
}

out(`\nsession file  : ${kb(statSync(file).size)} total`);
out(`frame messages: ${frameMsgs} (${kb(frameBytes)} of the file)`);
const ok = answered && frameMsgs >= 1 && frameBytes > 0;
out(`\n${ok ? "PASS" : "FAIL"} — the frame is in the conversation, not just in the request.`);

const probe = buildFrameMessage({
	record: {
		id: 1,
		exe: "x.exe",
		width: 1,
		height: 1,
		bytes: 1,
		hash: "0",
		timestamp: Date.now(),
		imageTokens: 0,
	},
	data: "AAAA",
	mimeType: "image/jpeg",
});
out(`buildFrameMessage -> ${JSON.stringify({ customType: probe.customType, blocks: probe.content.map((c) => c.type), display: probe.display })}`);
