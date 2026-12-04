// shared-rules — the block of registry/shared-rules.md that every Theia repo's CLAUDE.md carries.
// sync-agents writes the block with a fingerprint of its text; check-docs fails a hand-edited one.

import { createHash } from "node:crypto";
import { readFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";

const SOURCE = join(dirname(fileURLToPath(import.meta.url)), "..", "registry", "shared-rules.md");
export const START =
  "<!-- SHARED RULES: generated from ai/registry/shared-rules.md. Do not edit. -->";
const END = /<!-- END SHARED RULES(?: sha256:([0-9a-f]{12}))? -->/;

/** The shared rules as they stand in this checkout of `ai`. */
export function sharedRules() {
  return readFileSync(SOURCE, "utf8").trim();
}

/** The closing marker for `rules`, carrying the fingerprint of that text. */
export function endMarker(rules) {
  const hash = createHash("sha256").update(rules).digest("hex").slice(0, 12);
  return `<!-- END SHARED RULES sha256:${hash} -->`;
}

/** The block in `text` as {rules, end}, or null when `text` has no well-formed block. */
export function blockIn(text) {
  const start = text.indexOf(START);
  const end = start === -1 ? null : END.exec(text.slice(start));
  if (!end) return null;
  return { rules: text.slice(start + START.length, start + end.index).trim(), end: end[0] };
}

/** True when the block in `text` is exactly what sync-agents wrote, from any version of the rules. */
export function untouched(text) {
  const block = blockIn(text);
  return block !== null && block.end === endMarker(block.rules);
}

/** `text` with its block replaced by `rules`; throws when the markers are missing. */
export function withBlock(text, rules) {
  const block = blockIn(text);
  if (block === null)
    throw new Error(`The file has no "${START}" … "<!-- END SHARED RULES -->" block to replace.`);
  const start = text.indexOf(START);
  const tail = text.slice(text.indexOf(block.end, start) + block.end.length);
  return `${text.slice(0, start)}${START}\n${rules}\n${endMarker(rules)}${tail}`;
}
