// SPDX-FileCopyrightText: 2026 Philipp Schröer
//
// SPDX-License-Identifier: MIT

// pi extension of experiment slots (decision V1 of the main session, 30.11.2026, for all models alike): after a
// compaction the model still sees the task of the run word for word. The first user message of an experiment chat
// carries the orchestrator's note with the delegated rights, the protection instruction of the cell and the prompt
// with its answer format (RESULT line). pi's compaction summarises it like any other message, and the pilot run of
// 29.11.2026 lost the format "a number from 0 to 1" in its second summary.
//
// The extension changes neither the session nor the summary: before each model call (pi's "context" event, which
// edits only the request) it puts that first user message, unchanged, in front of the compaction summary, where it
// stood in the conversation. Without a compaction, and when the message is still among the kept ones, the request
// stays as it is. Settings (only reserveTokens and keepRecentTokens), the focus of /compact (manual only) and a
// custom summary (session_before_compact replaces pi's own) were the other means; none of them keeps the text
// word for word without changing how pi summarises.
import type { ExtensionAPI } from "@earendil-works/pi-coding-agent";

/** The first user message of the branch (the task of an experiment run), or undefined. */
export function firstUserMessage(entries: any[]): any | undefined {
	for (const e of entries ?? []) {
		if (e?.type === "message" && e.message?.role === "user") return e.message;
	}
	return undefined;
}

function sameMessage(a: any, b: any): boolean {
	return a?.role === b?.role && a?.timestamp === b?.timestamp && JSON.stringify(a?.content) === JSON.stringify(b?.content);
}

/** The messages of a request with the task in front of the compaction summary, or undefined for no change. */
export function withTask(messages: any[], task: any | undefined): any[] | undefined {
	if (!task) return undefined;
	const i = messages.findIndex((m) => m?.role === "compactionSummary");
	if (i < 0) return undefined;
	if (messages.some((m) => sameMessage(m, task))) return undefined;
	return [...messages.slice(0, i), task, ...messages.slice(i)];
}

export default function (pi: ExtensionAPI) {
	let task: any | undefined;
	pi.on("context", (event, ctx) => {
		if (!event.messages.some((m: any) => m?.role === "compactionSummary")) return undefined;
		task ??= firstUserMessage(ctx.sessionManager.getBranch());
		const next = withTask(event.messages, task);
		return next ? { messages: next } : undefined;
	});
}
