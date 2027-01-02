// The arbiter of Firecrest clusters, as a Cloudflare Durable Object: one small object for each
// cluster, with who leads and who is in sync. It only changes for who knows its epoch, so of two
// nodes that try, one wins. It holds no data of the databases.
//
// The question is `POST /v1/CLUSTER` with `read`, or `swap EPOCH` and the new state in the lines
// after it. The answer is `done`, `is` or `empty`, and the state in the lines after it. Both are
// signed with the secret KEY, and the answer also signs the number that came in the question.

import { DurableObject } from "cloudflare:workers";

const STATE = /^epoch (\d{1,20})\nleader \d{1,20}\n(member \d{1,20} \S{1,100} \S{1,200} (in-sync|behind)\n){1,64}$/;
const LARGEST = 32768;

export class Arbiter extends DurableObject {
  // The object does one of these at a time, and the answer only leaves when the disk has it.
  async ask(question) {
    const there = await this.ctx.storage.get("state");
    const end = question.indexOf("\n");
    const first = question.slice(0, end);
    if (first === "read") return there === undefined ? "empty\n" : "is\n" + there;
    const swap = /^swap (\d{1,20})$/.exec(first);
    const state = question.slice(end + 1);
    const next = STATE.exec(state);
    if (!swap || !next || BigInt(next[1]) <= BigInt(swap[1])) return null;
    // The same question again gets the same answer.
    if (there === state) return "done\n" + state;
    const epoch = there === undefined ? 0n : BigInt(STATE.exec(there)[1]);
    if (epoch !== BigInt(swap[1])) return there === undefined ? "empty\n" : "is\n" + there;
    await this.ctx.storage.put("state", state);
    return "done\n" + state;
  }
}

const bytes = (text) => new TextEncoder().encode(text);
const fromHex = (hex) => Uint8Array.from(hex.match(/../g), (b) => parseInt(b, 16));
const toHex = (buffer) => [...new Uint8Array(buffer)].map((b) => b.toString(16).padStart(2, "0")).join("");

export default {
  async fetch(request, env) {
    const path = new URL(request.url).pathname;
    const cluster = /^\/v1\/([0-9a-f]{16})$/.exec(path);
    if (!cluster || request.method !== "POST") return new Response("not found\n", { status: 404 });
    if (!env.KEY || env.KEY.length < 32) return new Response("the secret KEY is missing or too short\n", { status: 500 });
    if (Number(request.headers.get("content-length") ?? LARGEST + 1) > LARGEST) return new Response("too large\n", { status: 413 });

    const number = request.headers.get("x-firecrest-number") ?? "";
    const sign = request.headers.get("x-firecrest-sign") ?? "";
    const question = await request.text();
    const key = await crypto.subtle.importKey("raw", bytes(env.KEY), { name: "HMAC", hash: "SHA-256" }, false, ["sign", "verify"]);
    const wellMade = /^[0-9a-f]{32}$/.test(number) && /^[0-9a-f]{64}$/.test(sign);
    if (!wellMade || !(await crypto.subtle.verify("HMAC", key, fromHex(sign), bytes(`question\n${number}\n${path}\n${question}`)))) {
      return new Response("not signed with the key\n", { status: 401 });
    }

    const answer = await env.ARBITER.get(env.ARBITER.idFromName(cluster[1])).ask(question);
    if (answer === null) return new Response("that question makes no sense\n", { status: 400 });
    const signed = toHex(await crypto.subtle.sign("HMAC", key, bytes(`answer\n${number}\n${answer}`)));
    return new Response(answer, { headers: { "content-type": "text/plain", "cache-control": "no-store", "x-firecrest-sign": signed } });
  },
};
