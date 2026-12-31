/** Shared helpers for manual scratch probes. NOT part of the package. */

import { spawn, type ChildProcessWithoutNullStreams } from "node:child_process";
import { readdirSync } from "node:fs";
import { join } from "node:path";

export interface RpcEvent {
	type: string;
	id?: string;
	command?: string;
	success?: boolean;
	data?: Record<string, unknown>;
	method?: string;
	statusText?: string;
	message?: string | ({ role?: string; content?: unknown } & Record<string, unknown>);
	text?: string;
	disposition?: string;
}

export interface RpcClient {
	child: ChildProcessWithoutNullStreams;
	send(payload: Record<string, unknown>): Promise<RpcEvent>;
	ask(message: string, seconds?: number): Promise<boolean>;
	settle(seconds?: number): Promise<boolean>;
	kill(): void;
	events: RpcEvent[];
	statuses: string[];
	notices: string[];
}

export function out(line: string): void {
	process.stdout.write(`${line}\n`);
}

export function parseJson<T>(line: string): T | null {
	try {
		return JSON.parse(line) as T;
	} catch {
		return null;
	}
}

export function findJsonlFiles(dir: string): Set<string> {
	const found = new Set<string>();
	for (const entry of readdirSync(dir, { withFileTypes: true })) {
		const target = entry.isDirectory() ? join(dir, entry.name) : dir;
		for (const file of readdirSync(target)) {
			if (file.endsWith(".jsonl")) found.add(join(target, file));
		}
	}
	return found;
}

export function extractAssistantText(events: RpcEvent[]): string {
	const parts: string[] = [];
	for (const event of events) {
		if (event.type !== "message_end" || typeof event.message !== "object" || event.message === null) continue;
		const content = event.message.content as { type: string; text?: string }[] | undefined;
		for (const block of content ?? []) {
			if (block.type === "text" && block.text) parts.push(block.text);
		}
	}
	return parts.join(" ");
}

function respondUiRequest(
	child: ChildProcessWithoutNullStreams,
	event: RpcEvent,
	game: string,
	statuses: string[],
	notices: string[],
): void {
	if (event.id && event.method === "confirm") {
		child.stdin.write(`${JSON.stringify({ type: "extension_ui_response", id: event.id, confirmed: true })}\n`);
	}
	if (event.id && event.method === "select") {
		const options = (event.data as { options?: { label?: string }[] } | undefined)?.options ?? [];
		const match = options.find((o) => (o.label ?? "").includes(game));
		child.stdin.write(`${JSON.stringify({ type: "extension_ui_response", id: event.id, value: match?.label })}\n`);
	}
	if (event.method === "setStatus") statuses.push(String(event.statusText ?? ""));
	if (event.method === "notify") notices.push(String(event.message ?? ""));
}

export async function bootAndBind(client: RpcClient, game: string): Promise<RpcEvent> {
	await client.send({ type: "get_state" });
	await new Promise((r) => setTimeout(r, 1200));
	return client.send({ type: "prompt", message: `/gs play ${game}` });
}

interface RpcRuntime {
	child: ChildProcessWithoutNullStreams;
	pending: Map<string, (e: RpcEvent) => void>;
	events: RpcEvent[];
	statuses: string[];
	notices: string[];
	game: string;
	onSettled: () => void;
}

function attachStdout(rt: RpcRuntime): void {
	let buffer = "";
	rt.child.stdout.on("data", (chunk: Buffer) => {
		buffer += chunk.toString();
		const lines = buffer.split("\n");
		buffer = lines.pop() ?? "";
		for (const line of lines) {
			if (!line.trim()) continue;
			const event = parseJson<RpcEvent>(line);
			if (!event) continue;
			rt.events.push(event);
			if (event.type === "agent_settled") rt.onSettled();
			if (event.type === "extension_ui_request") {
				respondUiRequest(rt.child, event, rt.game, rt.statuses, rt.notices);
				continue;
			}
			if (event.id && rt.pending.has(event.id)) {
				rt.pending.get(event.id)?.(event);
				rt.pending.delete(event.id);
			}
		}
	});
}

export function startRpc(launcher: string, args: string[], game: string): RpcClient {
	const child = spawn(process.execPath, [launcher, ...args], { stdio: ["pipe", "pipe", "pipe"] });
	const pending = new Map<string, (e: RpcEvent) => void>();
	const events: RpcEvent[] = [];
	const statuses: string[] = [];
	const notices: string[] = [];
	let nextId = 1;
	let settled = false;

	attachStdout({ child, pending, events, statuses, notices, game, onSettled: () => { settled = true; } });

	const send = (payload: Record<string, unknown>): Promise<RpcEvent> =>
		new Promise((resolve) => {
			const id = String(nextId++);
			pending.set(id, resolve);
			child.stdin.write(`${JSON.stringify({ ...payload, id })}\n`);
		});

	const settle = async (seconds = 90): Promise<boolean> => {
		for (let i = 0; i < seconds; i++) {
			await new Promise((r) => setTimeout(r, 1000));
			if (settled) return true;
		}
		return false;
	};

	const ask = async (message: string, seconds = 120): Promise<boolean> => {
		settled = false;
		await send({ type: "prompt", message });
		return settle(seconds);
	};

	return { child, send, ask, settle, kill: () => child.kill(), events, statuses, notices };
}
