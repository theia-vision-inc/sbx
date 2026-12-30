#!/usr/bin/env node
// check-docs — fail when a repo's docs drift: links, INDEX.md routing and size, ADR numbers and
// History dates, wrapped prose, the shared rules block, committed agent working files; and, in a pull
// request, its own History mistakes, mentions of files it removes, and READMEs it makes too long.
// Run from a repo root; CI runs it through .github/actions/check-docs.

import { execFileSync } from "node:child_process";
import { lstatSync, readFileSync } from "node:fs";
import { basename, dirname, join, normalize } from "node:path";
import { fileURLToPath } from "node:url";
import { START, untouched } from "./shared-rules.mjs";

const ADR_DIR = "docs/decisions";
const INDEX_LIMIT = 16 * 1024;
const README_WORDS = 1500;
const PARAGRAPH_WORDS = 80;
const ADR_FILE = /^(\d{4})-[a-z0-9][a-z0-9-]*\.md$/;
const HISTORY = /^## History[ \t]*$/m;
const ENTRY = /^### (\S+)/gm;
const DATE = /^\d{4}-\d{2}-\d{2}$/;
const SCHEME = /^([a-z][a-z0-9+.-]*:|\/\/)/i;
const AGENT_WORK = /(^|\/)(docs\/superpowers|\.superpowers)\//;
const BLOCK_START =
  /^(\s*([-*+]\s|\d+[.)]\s|#{1,6}\s|\[[^\]]+\]:|\||```|~~~|---\s*$|\s*$)|<!--|<\/?[a-zA-Z]+[\s>/])/;

/** 1-based line numbers where a prose line continues the previous prose line. */
export function wrappedLines(text) {
  const lines = text.split("\n");
  const hits = [];
  let fence = false;
  let front = lines[0]?.trim() === "---";
  for (let i = 1; i < lines.length; i++) {
    const cur = lines[i].trim();
    if (front) {
      if (cur === "---") front = false;
      continue;
    }
    if (cur.startsWith("```") || cur.startsWith("~~~")) {
      fence = !fence;
      continue;
    }
    if (fence) continue;
    const prev = lines[i - 1];
    const p = prev.trim();
    if (p.startsWith("```") || p.startsWith("~~~") || p === "---") continue;
    if (p.length > 1 && p.startsWith(">") && cur.length > 1 && cur.startsWith(">")) {
      hits.push(i + 1);
      continue;
    }
    const prevProse = p !== "" && !BLOCK_START.test(prev) && !prev.endsWith("  ");
    const prevItem = /^\s*([-*+]\s|\d+[.)]\s)/.test(prev);
    const quote = p.startsWith(">") || cur.startsWith(">");
    if ((prevProse || prevItem) && !quote && !BLOCK_START.test(lines[i])) hits.push(i + 1);
  }
  return hits;
}

/** Relative link targets as {line, target}, outside code fences and code spans. */
function links(text) {
  const found = [];
  let fence = false;
  text.split("\n").forEach((raw, i) => {
    if (/^\s*(```|~~~)/.test(raw)) fence = !fence;
    if (fence) return;
    const line = raw.replace(/(`+)[\s\S]*?\1/g, "");
    const inline = /!?\[(?:[^\]\\]|\\.)*\]\(\s*(<[^>]*>|[^)\s]+)[^)]*\)/g;
    const targets = [...line.matchAll(inline)].map((m) => m[1]);
    const ref = /^\s{0,3}\[(?!\^)[^\]]+\]:\s*(<[^>]*>|\S+)/.exec(line);
    if (ref) targets.push(ref[1]);
    for (const t of targets) {
      const target = t.replace(/^<|>$/g, "");
      if (!SCHEME.test(target) && !target.startsWith("#")) found.push({ line: i + 1, target });
    }
  });
  return found;
}

/** Repo-relative path a link in `file` points at, or null when it leaves the repo. */
function resolve(file, target) {
  const raw = target.split("#")[0].split("?")[0];
  let path = raw;
  try {
    path = decodeURI(raw);
  } catch {}
  const joined = path.startsWith("/") ? path.slice(1) : join(dirname(file), path);
  const rel = normalize(joined).replace(/\/$/, "");
  if (rel === "." || rel === "") return "";
  return rel.startsWith("..") ? null : rel;
}

/** `text` with every line inside a code fence blanked to spaces, so offsets and line numbers hold. */
function unfenced(text) {
  let open = null;
  return text
    .split("\n")
    .map((line) => {
      const marker = /^\s*(`{3,}(?=[^`]*$)|~{3,})/.exec(line)?.[1];
      if (!open && !marker) return line;
      if (!open) open = marker;
      else if (marker?.startsWith(open) && line.trim() === marker) open = null;
      return " ".repeat(line.length);
    })
    .join("\n");
}

/** An ADR's text as [the decision above `## History`, the entries below it]. */
function splitHistory(text) {
  const at = unfenced(text).search(HISTORY);
  if (at < 0) return [text, ""];
  return [text.slice(0, at), text.slice(at).replace(/^.*\n?/, "")];
}

/** A History line with what an ADR renumbering may change (link targets, numbers) blanked. */
const settled = (line) =>
  line
    .trim()
    .replace(/\]\([^)]*\)/g, "]()")
    .replace(/\d{4}/g, "0000");

/** True when `heading` is the past heading `was`, or `was` with the ticket it lacked. */
const keepsHeading = (was, heading) =>
  settled(heading) === settled(was) ||
  (!/THE-\d/.test(was) && settled(heading.replace(/ \(THE-\d+\)\s*$/, "")) === settled(was));

/** How many of a past entry's lines `entry` still holds, in order; 0 when it is another entry. */
function linesKept(past, entry) {
  if (!keepsHeading(past[0], entry[0])) return 0;
  let kept = 1;
  for (const line of entry.slice(1)) {
    if (kept < past.length && settled(line) === settled(past[kept])) kept++;
  }
  return kept;
}

/** The `### ` entries of a History as {date, lines}, blank lines dropped. */
function historyEntries(history) {
  const lines = history.split("\n");
  const entries = [];
  unfenced(history)
    .split("\n")
    .forEach((line, i) => {
      const date = /^### (\S+)/.exec(line)?.[1];
      if (date) entries.push({ date, lines: [] });
      if (lines[i].trim()) entries.at(-1)?.lines.push(lines[i]);
    });
  return entries;
}

/** What a pull request did wrong to one ADR's History, given the ADR's text on the base and now. */
export function historyDrift(base, head) {
  const now = historyEntries(splitHistory(head)[1]);
  const kept = [];
  for (const { lines } of historyEntries(splitHistory(base)[1])) {
    const found = now.map((e, i) => (kept.includes(i) ? 0 : linesKept(lines, e.lines)));
    const most = Math.max(0, ...found);
    if (most < lines.length)
      return [`a past History entry was edited or removed, at "${lines[most].slice(0, 60)}"`];
    const at = found.indexOf(most);
    kept.push(at);
  }
  const moved = kept.some((at, k) => at < kept[k - 1]);
  const dated = now
    .map(({ date }, i) => ({ date, judged: moved || !kept.includes(i) }))
    .filter((e) => DATE.test(e.date));
  return dated
    .filter((e, k) => e.judged && (dated[k - 1]?.date < e.date || dated[k + 1]?.date > e.date))
    .map((e) => `the History entry dated ${e.date} is out of order; History is newest first`);
}

/** Code spans as {line, span}, outside code fences. */
function spans(text) {
  const found = [];
  unfenced(text)
    .split("\n")
    .forEach((raw, i) => {
      for (const m of raw.matchAll(/(?<!`)`([^`\s]+)`(?!`)/g))
        found.push({ line: i + 1, span: m[1] });
    });
  return found;
}

const words = (text) => text.split(/\s+/).filter(Boolean).length;

/** What a pull request made too long in one README, given its text on the base ("" when new) and now. */
export function lengthGrowth(base, head) {
  const found = [];
  const [was, now] = [base, head].map((text) => words(unfenced(text)));
  if (now > README_WORDS && now > was) {
    found.push({
      line: 0,
      message: `is ${now} words, up from ${was}; a README over ${README_WORDS} words may only shrink, so cut it or move detail to a folder README, a doc or an ADR`,
    });
  }
  const before = unfenced(base)
    .split("\n")
    .map((line) => line.trim());
  unfenced(head)
    .split("\n")
    .forEach((raw, i) => {
      const line = raw.trim();
      if (line.startsWith("|") || words(line) <= PARAGRAPH_WORDS) return;
      const kept = before.indexOf(line);
      if (kept >= 0) {
        before[kept] = "";
        return;
      }
      found.push({
        line: i + 1,
        message: `this paragraph is ${words(line)} words; cut or split a new or edited one to ${PARAGRAPH_WORDS}`,
      });
    });
  return found;
}

/** Every drift in the repo at `root`, as {file, line, message}; empty when the docs are sound.
 * With `base`, the commit a pull request merges into, the pull request's own change is judged too. */
export function problems(root, base = null) {
  const listed = git(
    root,
    "ls-files",
    "-z",
    "--cached",
    "--others",
    "--exclude-standard",
    "--deduplicate",
  )
    .split("\0")
    .filter(Boolean);
  const files = new Set(listed.filter((f) => lstatSafe(join(root, f))));
  const dirs = new Set([...files].flatMap(ancestors));
  const exists = (rel) => rel === "" || files.has(rel) || dirs.has(rel);
  const docs = [...files].filter(
    (f) => f.endsWith(".md") && !lstatSync(join(root, f)).isSymbolicLink(),
  );
  const out = [];
  const edges = new Map();

  for (const file of docs) {
    const text = readFileSync(join(root, file), "utf8");
    for (const line of wrappedLines(text)) {
      out.push({
        file,
        line,
        message: "prose continues the previous line; write one line per paragraph",
      });
    }
    const targets = [];
    for (const { line, target } of links(text)) {
      const rel = resolve(file, target);
      if (rel === null)
        out.push({ file, line, message: `${target} leaves the repository; link its URL` });
      else if (!exists(rel)) out.push({ file, line, message: `${target} does not exist` });
      else targets.push(rel);
    }
    edges.set(file, targets);
  }

  if (base) {
    const before = new Set(git(root, "ls-tree", "-r", "-z", "--name-only", base).split("\0"));
    const removed = (rel) => rel?.includes("/") && before.has(rel) && !exists(rel);
    for (const file of docs) {
      const adr = dirname(file) === ADR_DIR;
      const readme = basename(file) === "README.md";
      const text = readFileSync(join(root, file), "utf8");
      const was = (adr || readme) && before.has(file) ? git(root, "show", `${base}:${file}`) : "";
      if (adr) {
        for (const message of historyDrift(was, text)) out.push({ file, line: 0, message });
      }
      if (readme) out.push(...lengthGrowth(was, text).map((p) => ({ file, ...p })));
      for (const { line, span } of spans(adr ? splitHistory(text)[0] : text)) {
        if (removed(normalize(span)) || removed(resolve(file, span)))
          out.push({
            file,
            line,
            message: `${span} is removed by this pull request; update the text that names it`,
          });
      }
    }
  }

  if (!files.has("INDEX.md")) {
    out.push({
      file: "INDEX.md",
      line: 0,
      message: "missing; the root carries a topic → path INDEX",
    });
  } else {
    const size = lstatSync(join(root, "INDEX.md")).size;
    if (size > INDEX_LIMIT) {
      out.push({
        file: "INDEX.md",
        line: 0,
        message: `is ${size} bytes; INDEX.md is a router of short topic → path rows, so keep it within ${INDEX_LIMIT} bytes and move prose to the READMEs it links`,
      });
    }
    const routed = edges.get("INDEX.md");
    const topDirs = [...dirs].filter((d) => !d.includes("/") && !d.startsWith("."));
    for (const dir of topDirs) {
      if (!routed.some((t) => t === dir || t.startsWith(`${dir}/`))) {
        out.push({ file: "INDEX.md", line: 0, message: `no row routes to ${dir}/` });
      }
    }
    const reached = reach("INDEX.md", edges, files);
    for (const readme of docs.filter((f) => basename(f) === "README.md")) {
      if (!reached.has(readme)) {
        out.push({ file: readme, line: 0, message: "not reachable by links from INDEX.md" });
      }
    }
  }

  out.push(...adrProblems(root, files, edges));
  for (const file of files) {
    if (AGENT_WORK.test(file))
      out.push({
        file,
        line: 0,
        message:
          "agent working files are never committed; remove the file with `git rm --cached` and keep the folder in `.gitignore`",
      });
  }
  if (files.has("AGENTS.md")) {
    const text = readFileSync(join(root, "AGENTS.md"), "utf8");
    if (text.includes(START) && !untouched(text)) {
      out.push({
        file: "AGENTS.md",
        line: 0,
        message:
          "the shared rules block was edited here or never synced; run ai's `bin/sync-agents --rules AGENTS.md`",
      });
    }
  }
  return out;
}

function git(root, ...args) {
  return execFileSync("git", args, {
    cwd: root,
    encoding: "utf8",
    maxBuffer: Number.POSITIVE_INFINITY,
  });
}

function lstatSafe(path) {
  try {
    return lstatSync(path);
  } catch {
    return null;
  }
}

function ancestors(file) {
  const parts = file.split("/").slice(0, -1);
  return parts.map((_, i) => parts.slice(0, i + 1).join("/"));
}

/** Markdown files reachable from `start`; a link to a folder reaches its README.md. */
function reach(start, edges, files) {
  const seen = new Set([start]);
  const queue = [start];
  while (queue.length) {
    for (const t of edges.get(queue.shift()) ?? []) {
      const doc = files.has(t) ? t : `${t ? `${t}/` : ""}README.md`;
      if (edges.has(doc) && !seen.has(doc)) {
        seen.add(doc);
        queue.push(doc);
      }
    }
  }
  return seen;
}

function adrProblems(root, files, edges) {
  const adrs = [...files]
    .filter((f) => dirname(f) === ADR_DIR && f.endsWith(".md") && f !== `${ADR_DIR}/README.md`)
    .sort();
  if (!adrs.length) return [];
  const out = [];
  const index = edges.get(`${ADR_DIR}/README.md`);
  adrs.forEach((adr, i) => {
    const m = ADR_FILE.exec(basename(adr));
    if (!m) out.push({ file: adr, line: 0, message: "ADR file is not named NNNN-kebab-title.md" });
    else if (Number(m[1]) !== i + 1) {
      out.push({
        file: adr,
        line: 0,
        message: `ADR numbers have a gap or repeat; expected ${String(i + 1).padStart(4, "0")}`,
      });
    }
    const entries = splitHistory(readFileSync(join(root, adr), "utf8"))[1];
    for (const [, date] of unfenced(entries).matchAll(ENTRY)) {
      if (!DATE.test(date)) {
        out.push({
          file: adr,
          line: 0,
          message: `History entry "### ${date} …" does not start with its date (YYYY-MM-DD)`,
        });
      }
    }
    if (!index) return;
    if (!index.includes(adr))
      out.push({
        file: `${ADR_DIR}/README.md`,
        line: 0,
        message: `does not link ${basename(adr)}`,
      });
  });
  if (!index)
    out.push({ file: `${ADR_DIR}/README.md`, line: 0, message: "missing; it indexes every ADR" });
  return out;
}

/** The commit a pull request merges into, when the checkout is GitHub's merge commit; else null. */
function pullRequestBase(root) {
  const { GITHUB_EVENT_NAME, GITHUB_SHA } = process.env;
  if (GITHUB_EVENT_NAME !== "pull_request" || git(root, "rev-parse", "HEAD").trim() !== GITHUB_SHA)
    return null;
  const base = /^parent (\w+)$/m.exec(git(root, "cat-file", "commit", "HEAD"))[1];
  try {
    // A shallow checkout lacks the base; a full one must not be made shallow by the fetch.
    execFileSync("git", ["cat-file", "-e", `${base}^{commit}`], { cwd: root, stdio: "ignore" });
  } catch {
    try {
      execFileSync("git", ["fetch", "--quiet", "--depth=1", "origin", base], {
        cwd: root,
        stdio: "ignore",
        env: { ...process.env, GIT_TERMINAL_PROMPT: "0" },
      });
    } catch {
      process.stdout.write(
        "::warning::check-docs could not fetch the base commit, so the pull request rules did not run\n",
      );
      return null;
    }
  }
  return base;
}

function main() {
  const root = process.cwd();
  const found = problems(root, pullRequestBase(root));
  for (const p of found)
    process.stderr.write(`${p.file}${p.line ? `:${p.line}` : ""}: ${p.message}\n`);
  if (found.length) {
    process.stderr.write(`${found.length} docs problem(s)\n`);
    process.exit(1);
  }
  process.stdout.write(
    "docs: links resolve, INDEX.md routes every folder and README within its size limit, ADRs contiguous with dated History, prose one line per paragraph, shared rules untouched, no agent working files\n",
  );
}

if (basename(fileURLToPath(import.meta.url)) === basename(process.argv[1] ?? "")) main();
