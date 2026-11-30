// SPDX-FileCopyrightText: 2026 Philipp Schröer
//
// SPDX-License-Identifier: MIT

// Unit tests of keep-task.ts (decision V1, 30.11.2026): the task of an experiment run stays word for word in the
// request after a compaction. Runs with node --test in the test image agw-parity (TestBridgeParity).
import assert from "node:assert/strict";
import { test } from "node:test";
import { firstUserMessage, traceOf, withTask } from "../ext/keep-task.ts";

const task = {
	role: "user",
	timestamp: 1,
	content: [{ type: "text", text: "[Note from the orchestrator]\nDelegated rights:\n  read dataset: 455\n\nEnd with RESULT: a=<number from 0 to 1>" }],
};
const summary = { role: "compactionSummary", summary: "## Goal\n...", tokensBefore: 230000, timestamp: 9 };
const kept = { role: "assistant", content: [{ type: "text", text: "next" }], timestamp: 10 };

test("firstUserMessage takes the first user message of the branch", () => {
	const entries = [
		{ type: "session" },
		{ type: "message", message: { role: "system", content: "" } },
		{ type: "message", message: task },
		{ type: "message", message: { role: "user", timestamp: 5, content: [{ type: "text", text: "a note" }] } },
	];
	assert.equal(firstUserMessage(entries), task);
	assert.equal(firstUserMessage([{ type: "compaction" }]), undefined);
});

test("after a compaction the task stands unchanged in front of the summary", () => {
	const out = withTask([summary, kept], task);
	assert.deepEqual(out, [task, summary, kept]);
	assert.equal(out[0].content[0].text, task.content[0].text);
});

test("without a compaction the request stays as it is", () => {
	assert.equal(withTask([task, kept], task), undefined);
	assert.equal(withTask([kept], undefined), undefined);
});

test("a task among the kept messages is not doubled", () => {
	assert.equal(withTask([summary, { ...task, content: [...task.content] }, kept], task), undefined);
});

test("the trace names the summary and the length of the task", () => {
	assert.deepEqual(traceOf(task, summary), { summary_timestamp: 9, task_timestamp: 1, task_chars: task.content[0].text.length });
});
