"use strict";
const BOOT = window.__PANEL__;
const $ = s => document.querySelector(s);
const el = (tag, cls, text) => {
	const e = document.createElement(tag);
	if (cls) {
		e.className = cls;
	}
	if (text !== undefined) {
		e.textContent = text;
	}
	return e;
};

const api = {
	async get(path) {
		const r = await fetch(path, { headers: { "X-Formal-Gates-Window": BOOT.window } });
		const j = await r.json().catch(() => ({}));
		if (!r.ok) {
			throw new Error(j.error || ("HTTP " + r.status));
		}
		return j;
	},
	async post(path, body) {
		const r = await fetch(path, {
			method: "POST",
			headers: { "Content-Type": "application/json", "X-Formal-Gates-Token": BOOT.token, "X-Formal-Gates-Window": BOOT.window },
			body: JSON.stringify(body),
		});
		const j = await r.json().catch(() => ({}));
		if (!r.ok) {
			const e = new Error(j.error || ("HTTP " + r.status));
			e.status = r.status;
			throw e;
		}
		return j;
	},
};

// Configurable responsibilities; every repeated batch/slice/merge node maps
// back to one of these keys. round is the persisted roundLimits key; switchless
// marks a node enabled by the nodes that feed it, without a switch of its own.
const RESP = [
	{ id: "product-review", rh: "跑满后每加一轮需你授权" },
	{ id: "start-readiness", rh: "跑满后每加一轮需你授权" },
	{ id: "development" },
	{ id: "qa-blackbox", rh: "同一处审查不通过达到上限后由主代理裁决", warning: "黑盒 QA 涉及实际操作与验证，工作量、耗时和 token 消耗可能较大。建议搭配真实测试平台使用。" },
	{ id: "qa-whitebox", rh: "同一处审查不通过达到上限后由主代理裁决" },
	{ id: "gate", d: "已选普通门 + 合并门" },
	{ id: "repair", rh: "验证轮与返修轮合计达到上限后需授权", d: "已成立问题的返修" },
	{ id: "judgement", d: "决定返修后哪些测试和门要重做。随 QA 和质量门启用，没有单独的开关。" },
].map(n => ({ ...n, t: BOOT.dutyNames[n.id] }));
const LABEL = Object.fromEntries(RESP.map(n => [n.id, n.t]));
const BUILTIN = "默认";
// Node box width in px; must match .node width in style.css.
const NODE_W = 220;
const SVG_NS = "http://www.w3.org/2000/svg";

let state = null;          // last /api/state payload
let winInfo = null;        // last /api/window payload
let drawn = "";            // the payloads the page shows
let editing = null;        // configuration name being edited
let editingScope = "project";
let work = null;           // browser-only draft
let enabledNodes = {};
let nodeEdits = null;
let dirty = false;
let gateEditor = null;     // unsaved gate content is independent of configuration drafts
let baselineRev = null;    // overlay revisions the draft was read against
let sel = null;            // selected responsibility (a RESP id, shared by repeated graph nodes)
let selKey = null;         // clicked graph node key; distinct instances of one resp differ
let saveMode = false;
let saving = false;
let runID = BOOT.runId || null; // selected run; "" means library view
let closing = false;
let optSeq = 0;            // stale async guard for execution options
let gone = false;
let downSince = 0;         // first failure of the current poll-failure streak; a successful poll clears it
let pendingDo = null;      // continuation to run after a successful dirty-guard save
let inspShown = null;      // inspector inputs the mounted form reflects
let inspGen = 0;           // bumped on each inspector rebuild so stale async work bails
let requirementContext = "";
let requirementSeq = 0;
const boundOpen = {};      // configuration name -> bound-run list expanded


// ---------- configuration draft ----------
function setSel(arr, v, on) {
	arr = (arr || []).slice();
	const i = arr.indexOf(v);
	if (on && i < 0) {
		arr.push(v);
	}
	if (!on && i >= 0) {
		arr.splice(i, 1);
	}
	return arr;
}
function setDraft(view = state.blank) {
	work = structuredClone(view.configuration);
	enabledNodes = view.enabledNodes;
}
function nodeEnabled(id) {
	return enabledNodes[id] !== false;
}
function toggleDraftNode(node) {
	const draft = work;
	const edit = Promise.resolve(nodeEdits).then(async () => {
		if (work !== draft) {
			return;
		}
		const { flowSelection, qaModes } = draft;
		const result = await api.post("/api/configurations", {
			root: BOOT.root, operation: "draft-node", node, enabled: !nodeEnabled(node),
			candidate: { flowSelection, qaModes },
		});
		if (work === draft) {
			draft.flowSelection = result.configuration.flowSelection;
			draft.qaModes = result.configuration.qaModes;
			enabledNodes = result.enabledNodes;
			change();
		}
	}).catch(e => toast(e.message));
	nodeEdits = edit;
	edit.finally(() => {
		if (nodeEdits === edit) {
			nodeEdits = null;
		}
	});
}
async function finishNodeEdits() {
	while (nodeEdits) {
		await nodeEdits;
	}
}
function roundKey(id) {
	const m = RESP.find(n => n.id === id);
	return m ? m.round : null;
}
function roundOf(work, id) {
	const k = roundKey(id);
	return (work.roundLimits && work.roundLimits[k]) || state.roundDefaults[k];
}
function setRound(work, id, v) {
	const k = roundKey(id);
	if (!work.roundLimits) {
		work.roundLimits = {};
	}
	work.roundLimits[k] = v;
}
function execOf(work, id) {
	return (work.execution && work.execution[id]) || {};
}
function setExec(work, id, patch) {
	if (!work.execution) {
		work.execution = {};
	}
	const cur = work.execution[id] || {};
	work.execution[id] = {
		provider: patch.provider !== undefined ? patch.provider : cur.provider || "",
		model: patch.model !== undefined ? patch.model : cur.model || "",
		reasoningEffort: patch.reasoningEffort !== undefined ? patch.reasoningEffort : cur.reasoningEffort || "",
		...((patch.options !== undefined || cur.options) ? { options: { ...(patch.options !== undefined ? patch.options : cur.options) } } : {}),
	};
}
// Gates: undefined/null = all discovered ordinary gates; array = explicit list.
function gatesAll(work) {
	return work.gates === undefined || work.gates === null;
}
function configurationSignature(configuration, enabled = enabledNodes) {
	const nodes = RESP.map(({ id, round }) => {
		const choice = execOf(configuration, id);
		return [enabled[id], round ? roundOf(configuration, id) : null,
			choice.provider || "", choice.model || "", choice.reasoningEffort || "",
			Object.entries(choice.options || {}).sort(([a], [b]) => a.localeCompare(b))];
	});
	return JSON.stringify([nodes, gatesAll(configuration) ? null : [...new Set(configuration.gates)].sort()]);
}
function matchingConfiguration() {
	const signature = configurationSignature(work);
	const matches = (state.configurations || []).filter(o => configurationSignature(o.configuration, o.enabledNodes) === signature);
	return matches.find(o => o.name === editing) || matches.find(o => o.name === currentName()) || matches[0];
}
// ---------- gate catalog display ----------
const GATE_LAYERS = ["package", "user", "project"]; // ascending precedence
function gateLayerName(layer) {
	return { package: "内置", user: "用户层", project: "项目层" }[layer] || layer;
}
function gateLayerShort(layer) {
	return { package: "内置", user: "用户", project: "项目" }[layer] || layer;
}
// The layer directly below the effective one, when the gate overrides it.
function gateOverrideTag(g) {
	return g.layers.length > 1 ? "覆盖" + gateLayerName(g.layers[g.layers.length - 2]) : "";
}
// First prose line of a gate: headings and list/quote markers stripped.
function gateSummary(content) {
	const body = (content || "").replace(/\r\n?/g, "\n").replace(/^---[ \t]*\n[\s\S]*?\n---[ \t]*(?:\n|$)/, "");
	for (const raw of body.split("\n")) {
		const line = raw.trim();
		if (!line || /^#{1,6}\s/.test(line) || /^(```|~~~)/.test(line) || /^([-*_])(\s*\1){2,}$/.test(line)) {
			continue;
		}
		return line.replace(/^(>\s*|[-*+]\s+|\d+[.)]\s+)/, "").replace(/[*_`]/g, "");
	}
	return "";
}
function gateLayerHint(id, chosen, catalog) {
	const existing = catalog?.gates.find(g => g.id === id);
	if (!existing || !chosen.length) {
		return "";
	}
	const same = chosen.filter(layer => existing.layers.includes(layer));
	if (same.length) {
		return `上次读取的目录显示${same.map(gateLayerName).join("、")}已有同名门`;
	}
	const top = Math.max(...chosen.map(layer => GATE_LAYERS.indexOf(layer)));
	const layer = gateLayerName(existing.layer);
	return GATE_LAYERS.indexOf(existing.layer) > top
		? `按上次读取的目录，${layer}同名门仍会生效`
		: `按上次读取的目录，新门会覆盖${layer}的同名门`;
}
// ---------- safe Markdown preview ----------
// Every text run is HTML-escaped before markup is added, so user HTML never
// reaches the page as markup.
function escapeHTML(s) {
	return s.replace(/[&<>"']/g, c => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" })[c]);
}
function mdInline(s) {
	return s.split(/(`[^`]+`)/).map((part, i) => i % 2
		? "<code>" + escapeHTML(part.slice(1, -1)) + "</code>"
		: escapeHTML(part)
			.replace(/(\*\*|__)(?=\S)(.+?)(?<=\S)\1/g, "<strong>$2</strong>")
			.replace(/\*(?=\S)(.+?)(?<=\S)\*/g, "<em>$1</em>")).join("");
}
const MD_ITEM = /^\s*([-*+]|\d+[.)])\s+(.*)$/;
const mdIndent = l => l.match(/^\s*/)[0].replace(/\t/g, "  ").length;
const mdHeading = l => l.match(/^\s{0,3}(#{1,6})\s+(.*)$/);
const mdRule = l => /^\s{0,3}([-*_])(\s*\1){2,}\s*$/.test(l);
const mdFence = l => l.match(/^\s*(```|~~~)/);
const mdBlockStart = l => !!(mdHeading(l) || mdRule(l) || mdFence(l) || /^\s*>/.test(l));
// mdList renders the list starting at lines[i]; deeper-indented items nest.
function mdList(lines, i) {
	const base = mdIndent(lines[i]);
	const first = lines[i].match(MD_ITEM)[1];
	const ordered = /\d/.test(first);
	const start = ordered ? parseInt(first, 10) : 1;
	let html = ordered ? (start !== 1 ? `<ol start="${start}">` : "<ol>") : "<ul>";
	let item = null;
	while (i < lines.length) {
		const l = lines[i];
		if (!l.trim()) {
			let j = i + 1;
			while (j < lines.length && !lines[j].trim()) {
				j++;
			}
			if (j < lines.length && mdIndent(lines[j]) >= base && (MD_ITEM.test(lines[j]) || mdIndent(lines[j]) > base)) {
				i = j;
				continue;
			}
			break;
		}
		const indent = mdIndent(l), m = l.match(MD_ITEM);
		if (m && indent === base) {
			if (item !== null) {
				html += "<li>" + item + "</li>";
			}
			item = mdInline(m[2]);
			i++;
			continue;
		}
		if (m && indent > base) {
			const [sub, next] = mdList(lines, i);
			item += sub;
			i = next;
			continue;
		}
		if (indent < base || m || mdBlockStart(l)) {
			break;
		}
		item += "<br>" + mdInline(l.trim());
		i++;
	}
	if (item !== null) {
		html += "<li>" + item + "</li>";
	}
	return [html + (ordered ? "</ol>" : "</ul>"), i];
}
// renderMarkdown supports headings, paragraphs with line breaks, nested
// ordered/unordered lists, quotes, rules, fenced code, inline code, bold and
// italic; it returns escaped HTML.
function renderMarkdown(src) {
	const lines = src.replace(/\r\n?/g, "\n").split("\n");
	const out = [];
	let i = 0;
	while (i < lines.length) {
		const line = lines[i];
		if (!line.trim()) {
			i++;
			continue;
		}
		const fence = mdFence(line);
		if (fence) {
			const body = [];
			for (i++; i < lines.length && !lines[i].trim().startsWith(fence[1]); i++) {
				body.push(lines[i]);
			}
			i++;
			out.push("<pre><code>" + escapeHTML(body.join("\n")) + "</code></pre>");
			continue;
		}
		const h = mdHeading(line);
		if (h) {
			out.push(`<h${h[1].length}>${mdInline(h[2].trim())}</h${h[1].length}>`);
			i++;
			continue;
		}
		if (mdRule(line)) {
			out.push("<hr>");
			i++;
			continue;
		}
		if (/^\s*>/.test(line)) {
			const quoted = [];
			for (; i < lines.length && /^\s*>/.test(lines[i]); i++) {
				quoted.push(lines[i].replace(/^\s*>\s?/, ""));
			}
			out.push("<blockquote>" + renderMarkdown(quoted.join("\n")) + "</blockquote>");
			continue;
		}
		if (MD_ITEM.test(line)) {
			const [html, next] = mdList(lines, i);
			out.push(html);
			i = next;
			continue;
		}
		const para = [];
		for (; i < lines.length && lines[i].trim() && !mdBlockStart(lines[i]) && !MD_ITEM.test(lines[i]); i++) {
			para.push(mdInline(lines[i].trim()));
		}
		out.push("<p>" + para.join("<br>") + "</p>");
	}
	return out.join("");
}

// ---------- server state ----------
async function loadState() {
	state = await api.get("/api/state?root=" + encodeURIComponent(BOOT.root));
 for (const node of RESP) {
	node.round = state.roundLimitKeys[node.id];
	node.switchless = state.switchlessNodes.includes(node.id);
 }
	if (!baselineRev) {
		baselineRev = state.revisions;
	}
	return state;
}
async function selectInitialRun() {
	if (runID !== null) {
		return;
	}
	const first = BOOT.mode === "intake" ? null : ((state && state.runs) || []).find(isLiveRun);
	if (!first) {
		runID = "";
		return;
	}
	try {
		await api.post("/api/window/run", { window: BOOT.window, runId: first.runId });
		runID = first.runId;
	} catch (e) {
		if (e.status !== 409) {
			throw e;
		}
		runID = "";
	}
}
// The selected run: runID picks one; "" means library view; no selection falls
// back to the first live run. An intake window is always a fresh admission: it
// never inherits an existing run's locks, plan or binding.
function selectedRun() {
	if (BOOT.mode === "intake") {
		return null;
	}
	const runs = (state && state.runs) || [];
	if (runID === "") {
		return null;
	}
	if (runID) {
		return runs.find(r => r.runId === runID && !r.error) || null;
	}
	return runs.find(isLiveRun) || null;
}
function option(name) {
	return (state.configurations || []).find(o => o.name === name);
}
function boundRuns(name) {
	return (state.bindings && state.bindings[name]) || [];
}
// Runs are identified to users by their requirement document name, start
// time and status; a run without a requirement source falls back to a short
// id.  The full run id stays on tooltips and API values.
function shortRunId(id) {
	return (id || "").replace(/^run-/, "").slice(0, 12) || "?";
}
function runLabel(r) {
	if (r && r.error) {
		return `run ${shortRunId(r.runId)} · 无法读取`;
	}
	const t = r && r.startedAt ? new Date(r.startedAt) : null;
	const when = t && !isNaN(t) ? `${t.getMonth() + 1}-${t.getDate()} ${String(t.getHours()).padStart(2, "0")}:${String(t.getMinutes()).padStart(2, "0")}` : "";
	const st = !r || isTerminalRun(r) ? "已结束" : r.status;
	const name = (r && r.requirement) || "run " + shortRunId(r && r.runId);
	return `${name}${when ? " · " + when : ""} · ${st}`;
}
function runRef(id) {
	const r = (state.runs || []).find(x => x.runId === id);
	return r ? runLabel(r) : "run " + shortRunId(id);
}
// The currently-effective configuration: the selected run's binding in run
// mode, else the enable pointer target.
function currentName() {
	const run = selectedRun();
	return run ? run.configuration : state.active;
}
// Node obligations belong to the selected run only when editing its bound
// configuration; other edits are library drafts without a lock story, and a
// finished run no longer holds its configuration.
function nodeState(id) {
	const run = selectedRun();
	if (!run || isTerminalRun(run) || editing !== run.configuration) {
		return null;
	}
	return (run.nodes || []).find(n => n.node === id) || null;
}
function isTerminalRun(run) {
	return run.status === "COMPLETE" || run.status === "ABORTED";
}
// A run that cannot be read is listed with its reason and cannot be selected.
function isLiveRun(run) {
	return !run.error && !isTerminalRun(run);
}
function selectedRunTerminal() {
	const r = ((state && state.runs) || []).find(x => x.runId === runID);
	return !!r && isTerminalRun(r);
}

// ---------- revision / external change ----------
function layersChanged(next) {
	const out = [];
	for (const k of ["user", "project"]) {
		if ((baselineRev || {})[k] !== (next.revisions || {})[k]) {
			out.push(k);
		}
	}
	return out;
}
function layerName(k) {
	return k === "user" ? "用户层" : "项目层";
}
let bannerTimer = null;
function banner(html, buttons, info) {
	const b = $("#banner");
	b.className = "banner show" + (info ? " info" : "");
	b.textContent = "";
	const span = el("span", "", html);
	b.appendChild(span);
	for (const btn of buttons || []) {
		b.appendChild(btn);
	}
	if (bannerTimer) {
		clearTimeout(bannerTimer);
	}
	if (info) {
		bannerTimer = setTimeout(() => b.classList.remove("show"), 5000);
	}
}
let lastLoadError = "";
// conflictActive tracks the unresolved dirty-vs-external-edit banner so
// transient toasts cannot clobber its resolution buttons.
let conflictActive = false;
async function onRevisionsChanged(layers) {
	await finishNodeEdits();
	const label = layers.map(layerName).join("、");
	if (!dirty) {
		baselineRev = state.revisions;
		await refreshEditing();
		banner(label + "配置在别处被修改，已重新加载", null, true);
		return;
	}
	conflictActive = true;
	banner(`有未保存修改，但${label}配置在别处被修改`, [
		Object.assign(el("button", "", "重新加载（放弃草稿）"), {
			onclick: async () => {
				await refreshEditing();
				baselineRev = state.revisions;
				dirty = false;
				conflictActive = false;
				$("#banner").classList.remove("show");
				render();
			},
		}),
		Object.assign(el("button", "", "用我的覆盖"), {
			onclick: async () => {
				await loadState();
				baselineRev = state.revisions;
				try {
					const o = option(editing);
					await save(o ? o.scope || "project" : "project", editing, !!o);
					conflictActive = false;
					$("#banner").classList.remove("show");
				} catch (e) {
					toast(e.message);
				}
			},
		}),
	]);
}
async function refreshEditing() {
	const opt = option(editing);
	if (opt) {
		setDraft(opt);
	}
	render();
}

// ---------- library operations ----------
function setSaving(value) {
	saving = value;
	const toggle = $("#insp [data-f='enabled']");
	const node = nodeState(sel);
	if (toggle) {
		toggle.disabled = saving || !!node && !node.editable;
	}
}
async function save(scope, name, overwrite) {
	await finishNodeEdits();
	if (saving) {
		return;
	}
	const expected = baselineRev || state.revisions;
	let keepSel;
	setSaving(true);
	try {
		await api.post("/api/configurations", {
			root: BOOT.root, operation: "save", scope, name, candidate: work, overwrite: !!overwrite,
			expected,
		});
		keepSel = sel;
		// The draft and baseline come from the same read after the save.
		await loadState();
	} finally {
		setSaving(false);
	}
	baselineRev = state.revisions;
	editing = name;
	const stored = option(editing);
	if (stored) {
		setDraft(stored);
	}
	editingScope = (stored || {}).scope || scope;
	dirty = false;
	saveMode = false;
	conflictActive = false;
	sel = keepSel;
	render();
	savedTick();
	const next = pendingDo;
	pendingDo = null;
	if (next) {
		await next();
	}
}
function savedTick() {
	const m = $("#msg");
	const ok = el("span", "ok", "✓ 已保存");
	m.prepend(ok);
	setTimeout(() => ok.remove(), 2000);
}
function toast(text) {
	// While the conflict banner holds resolution buttons, transient errors go
	// to the footer message area instead of replacing it.
	if (conflictActive) {
		const m = $("#msg");
		const t = el("span", "ok", text);
		m.prepend(t);
		setTimeout(() => t.remove(), 4000);
		return;
	}
	banner(text, null, true);
}

// Reload the library after a mutation without touching the browser draft,
// unless the configuration being edited disappeared; then fall back to the
// preferred name or the active pointer target.
async function reloadLibrary(prefer) {
	await loadState();
	baselineRev = state.revisions;
	const cur = option(editing);
	if (cur) {
		editingScope = cur.scope || "project";
		if (!dirty) {
			setDraft(cur);
		}
	} else {
		editing = (prefer && option(prefer) ? prefer : null) || state.active || ((state.configurations || [])[0] || {}).name || BUILTIN;
		const o = option(editing);
		setDraft(o);
		editingScope = (o && o.scope) || "project";
		dirty = false;
	}
	render();
}

// guardDirtyThen routes every draft-losing navigation through the required
// Save / Discard / Cancel choice; Save enters save mode and continues once a
// named save succeeds.
async function guardDirtyThen(next) {
	await finishNodeEdits();
	if (!dirty) {
		await next();
		return;
	}
	const r = await dlg({ title: "未保存的修改", msg: "当前草稿有未保存修改。", ok: "保存", cancel: "放弃修改", extra: "取消" });
	if (r === "extra" || r === undefined) {
		return;
	}
	if (r === true) {
		pendingDo = next;
		openSaveMode();
		return;
	}
	dirty = false;
	conflictActive = false;
	await next();
}

// ---------- graph ----------
// buildGraph draws the real structure per §3.1.1: reviews → dependency-ordered
// development batches and their gates → parallel slices (each own dev + slice
// gates, no QA inside) → mainline merge → merge QA + merge gate →
// verification QA and ordinary gates in parallel → repair → verification.
// The engine selects the current draft, proposal or confirmed plan.
//
// Every repeated development node names its role in the label (开发批次 /
// 开发分片 / 开发分片 · 分片门) because those boxes are the only ones whose
// count is run-specific; the fixed review, merge and verification nodes keep
// their own names so a lane of batches never reads as one more review stage.
function buildGraph() {
	const run = selectedRun();
	const flow = (run && run.flow) || (!run && winInfo && winInfo.mode === "intake" && winInfo.flow);
	const draft = !!(flow && !flow.planConfirmed);
	const nodes = [], edges = [], groups = [];
	// X and Y are the column and row pitches in px. X stays wider than one node
	// box (NODE_W = 220, mirrored by .node width in style.css) so horizontal
	// neighbours never overlap and the r→l flow link keeps a channel of its
	// own. SLICE_DX is the batch pitch inside one slice lane, counted in X
	// units; 0.95 * X = 237.5px, still wider than NODE_W.
	const X = 250, Y = 150, SLICE_DX = 0.95;
	// put() places a node on the col/row lattice: x = 40 + col*X,
	// y = 50 + row*Y. op marks a non-configurable operation node — it carries
	// no resp, so nodeState()/execOf() never see it and it renders no status pill.
	// Its inspector is read-only. terminal marks a display-only end node that
	// closes the flow (the seal). Both flags describe the graph, not runtime
	// state.
	const put = (key, resp, label, sub, col, row, op, terminal, gateStatus) => {
		const node = { key, resp, label, sub, op: !!op, terminal: !!terminal, preview: draft && resp !== "product-review" && resp !== "start-readiness", gateStatus, x: 40 + col * X, y: 50 + row * Y };
		nodes.push(node);
		return node;
	};
	const link = (a, b, cls) => edges.push({ a, b, cls });
	const qaMergeResp = () => nodeEnabled("qa-whitebox") ? "qa-whitebox" : nodeEnabled("qa-blackbox") ? "qa-blackbox" : null;
	const verifyTail = col => {
		put("v-qa-b", "qa-blackbox", "验证·" + LABEL["qa-blackbox"], "执行验收", col, 0.4);
		put("v-qa-w", "qa-whitebox", "验证·" + LABEL["qa-whitebox"], "执行验收", col, 1.4);
		put("v-gate", "gate", "验证·" + LABEL.gate, "已选普通门", col, 2.4);
		// The repair column sits a stride and a half right of the verification
		// column (1.45 * X = 362.5px): the channel left between those columns
		// carries the return manifold that drawRepairLoops runs from the repair
		// node's bottom into each verification node's bottom.
		put("v-repair", "repair", LABEL.repair, "", col + 1.45, 1.4);
		// Seal closes the flow as a display-only terminal operation: its resp is
		// empty, so no nodeState()/execOf() lookup and no backend read or write
		// can name it; its graph identity supplies its read-only inspector. It sits 1.2 * X = 300px right of repair so the manifold
		// channel stays clear.
		put("v-seal", "", "封板 Seal", "终态操作 · 不可配置", col + 2.65, 1.4, true, true);
		link("v-repair", "v-seal");
		const heads = [];
		if (nodeEnabled("qa-blackbox")) {
			heads.push("v-qa-b");
		}
		if (nodeEnabled("qa-whitebox")) {
			heads.push("v-qa-w");
		}
		heads.push("v-gate");
		// The row above repair is free, so the card adds no height to the graph.
		put("v-judgement", "judgement", LABEL.judgement, "按需执行", col + 1.45, 0.4);
		for (const h of heads) {
			link(h, "v-judgement");
			link(h, "v-repair");
		}
		for (const h of heads) {
			link("v-repair", h, "loop");
		} // 返修后回到验证
		return heads;
	};
	const planned = (flow && flow.developmentBatches) || [];
	const planState = !draft ? "已确认拓扑" : flow.planSource === "proposal" ? "待定计划 · 作出决定并完成审查后才开工" : "草案 · 待审路线，审查后可调整";
	const slices = ((run && run.slices) || []).slice();
	for (const b of planned) {
		if (b.owner && b.owner !== "master-merge" && !slices.some(s => s.id === b.owner) && (draft || b.required === false)) {
			slices.push({ id: b.owner });
		}
	}
	const split = slices.length > 0;
	const batches = planned.filter(b => b.required !== false && (!draft || !b.owner || b.owner === "master-merge"));
	const initial = batches.filter(b => b.owner !== "master-merge" || !split);
	const integration = batches.filter(b => b.owner === "master-merge" && split);
	const entries = [];
	const masterGates = {};
	const sliceGatesByOwner = new Map();
	const ownerOf = new Map(planned.map(b => [b.id, b.owner]));
	const addBatch = (b, key, gateKey, col, row, slice) => {
		const preview = draft || !!(slice && (!slice.flow || !slice.flow.planConfirmed));
		const status = nodeStatusText("development", undefined, preview, b) || "";
		const label = slice ? "开发分片 " + slice.id + " · 批次 " + b.id : "开发批次 " + b.id;
		const sub = slice && slice.enteredMainline ? "已进主线，随主线配置" : [slice ? "" : b.owner || "", b.waitingReason || status].filter(Boolean).join(" · ");
		Object.assign(put(key, "development", label, sub, col, row), { preview, batch: b, planState });
		put(gateKey, "gate", slice ? "分片 " + slice.id + " · 批次 " + b.id + " 质量门" : "批次 " + b.id + " · 质量门", "已选普通门", col + (slice ? SLICE_DX : 1), row, false, false, preview ? undefined : b.gate && b.gate.status).preview = preview;
		const gates = slice ? sliceGatesByOwner.get(slice.id) : masterGates;
		gates[b.id] = gateKey;
		entries.push({ batch: b, key, gates });
		link(key, gateKey);
	};
	const tails = (list, gates = masterGates) => list.filter(b => !list.some(next => (next.dependsOn || []).includes(b.id))).map(b => gates[b.id]);
	const mergeTail = (fromKeys, col) => {
		put("op-merge", "", "主线合并", "不可配置操作", col, 1, true);
		for (const f of fromKeys) {
			link(f, "op-merge");
		}
		integration.forEach((b, i) => addBatch(b, "n-dev-" + b.id, "n-gate-" + b.id, col + 1 + i * 2, 1));
		const mergeHeads = integration.length ? tails(integration) : ["op-merge"];
		const next = col + integration.length * 2 + 1;
		const mqa = qaMergeResp();
		put("m-gate", "gate", "合并门", "", next, mqa ? 1.5 : 1);
		if (mqa) {
			put("m-qa", mqa, "合并 QA", mqa === "qa-whitebox" ? "跟随白盒配置" : "跟随黑盒配置", next, 0.5);
		}
		for (const f of mergeHeads) {
			link(f, "m-gate");
			if (mqa) {
				link(f, "m-qa");
			}
		}
		const heads = verifyTail(next + 1);
		for (const h of heads) {
			if (h === "v-gate") {
				link("m-gate", h);
			}
			else if (mqa) {
				link("m-qa", h);
			}
		}
	};
	put("n-product-review", "product-review", LABEL["product-review"], "", 0, 1);
	put("n-start-readiness", "start-readiness", LABEL["start-readiness"], "", 1, 1);
	link("n-product-review", "n-start-readiness");
	initial.forEach((b, i) => addBatch(b, "n-dev-" + b.id, "n-gate-" + b.id, 2 + i * 2, split ? 0.15 : 0.7));
	if (!planned.length && !split) {
		put("n-dev", "development", "开发路线待拟定", "批次与分片待拟定", 2, 0.15);
		link("n-start-readiness", "n-dev");
	}
	const devHeads = initial.length ? tails(initial) : !planned.length && !split ? ["n-dev"] : ["n-start-readiness"];
	// Blackbox design needs only the confirmed requirement and runs beside
	// development; whitebox design reads the development candidate, so it
	// follows development instead of being drawn in parallel with it.
	put("n-qa-blackbox", "qa-blackbox", LABEL["qa-blackbox"] + " 设计/审查", "与开发并行", 2, 1.6);
	link("n-start-readiness", "n-qa-blackbox");
	const whitebox = (col, row) => put("n-qa-whitebox", "qa-whitebox", LABEL["qa-whitebox"] + " 设计/审查", "开发候选完成后编写", col, row);
	if (split) {
		const sliceCol = 2 + Math.max(initial.length * 2, 1) + 0.6;
		const sliceGateCol = len => sliceCol + Math.max(len * 2 * SLICE_DX, SLICE_DX) + 0.15;
		const sliceGates = [];
		let widest = 1;
		for (const [i, s] of slices.entries()) {
			const gates = {};
			sliceGatesByOwner.set(s.id, gates);
			const row = 0.2 + i * 1.35;
			const childBatches = s.flow && s.flow.developmentBatches && s.flow.developmentBatches.length
				? s.flow.developmentBatches.map(batch => {
					const contract = planned.find(original => original.id === batch.id && original.owner === s.id);
					return contract ? { ...contract, required: batch.required, status: batch.status, running: batch.running, waitingReason: batch.waitingReason, gate: batch.gate } : batch;
				})
				: planned.filter(b => b.owner === s.id && (draft || b.required === false));
			widest = Math.max(widest, childBatches.length);
			childBatches.forEach((b, j) => addBatch(b, "sl-dev-" + s.id + "-" + b.id, "sl-batch-gate-" + s.id + "-" + b.id, sliceCol + j * 2 * SLICE_DX, row, s));
			const gt = "sl-gate-" + s.id;
			put(gt, "gate", "开发分片 " + s.id + " · 分片门", s.enteredMainline ? "已进主线" : "", sliceGateCol(childBatches.length), row);
			if (childBatches.length) {
				for (const key of tails(childBatches, gates)) {
					link(key, gt);
				}
			}
			else {
				const key = "sl-dev-" + s.id;
				put(key, "development", "开发分片 " + s.id, "开发计划待确认", sliceCol, row);
				link("n-start-readiness", key);
				link(key, gt);
			}
			sliceGates.push(gt);
			groups.push({ x: 20 + sliceCol * X, y: 22 + row * Y, w: X * Math.max(2, childBatches.length * 2 * SLICE_DX + 1.15), h: 26, label: "开发分片 " + s.id + (s.enteredMainline ? " · 已进主线，随主线配置" : "") });
		}
		const mergeCol = sliceCol + widest * 2 * SLICE_DX + 1.2;
		mergeTail([...devHeads.filter(key => key !== "n-start-readiness"), ...sliceGates], mergeCol);
		whitebox(mergeCol, 2.2);
		link("op-merge", "n-qa-whitebox");
	} else {
		verifyTail(2 + Math.max(initial.length * 2, 1) + 0.8);
		whitebox(2 + Math.max(initial.length * 2, 1) - 0.2, 2.4);
		for (const d of devHeads) {
			link(d, "v-gate");
			link(d, "n-qa-whitebox");
		}
	}
	// Batch IDs belong to their plan; cross-owner edges use the parent's IDs.
	for (const { batch: b, key, gates } of entries) {
		const deps = [];
		for (const id of b.dependsOn || []) {
			const ownerGates = sliceGatesByOwner.get(ownerOf.get(id));
			const source = gates[id] || masterGates[id] || (ownerGates && ownerGates[id]);
			if (source) {
				deps.push(source);
			}
		}
		for (const source of deps) {
			link(source, key);
		}
		if (split && b.owner === "master-merge") {
			if (!(b.dependsOn || []).some(id => integration.some(other => other.id === id))) {
				link("op-merge", key);
			}
		} else if (!deps.length) {
			link("n-start-readiness", key);
		}
	}

	// QA design/review feeds its verification-execution counterpart.
	if (nodeEnabled("qa-blackbox") && nodes.some(n => n.key === "v-qa-b")) {
		link("n-qa-blackbox", "v-qa-b");
	}
	if (nodeEnabled("qa-whitebox") && nodes.some(n => n.key === "v-qa-w")) {
		link("n-qa-whitebox", "v-qa-w");
	}
	if (planned.length) {
		groups.push({ x: 16, y: 0, w: 700, h: 26, label: planState });
	}
	return { nodes, edges, groups };
}

// ---------- view / pan / zoom ----------
// Auto-fit never shrinks below FIT_MIN: a wider graph overflows and pans
// instead of rendering node text illegibly small. The wheel, the zoom control
// and the whole-graph overview reach down to ZMIN; ZMAX caps every explicit
// zoom.
const FIT_MIN = 0.9, ZMIN = 0.4, ZMAX = 1.8;
// VIEW_PAD is the gap the pan boundary keeps between the content and the
// visible canvas edge. contentBox already adds 40px of breathing space around
// the outermost nodes, so the pad is a second, deliberate margin; it must stay
// >= fitContent's own margin m = 30, otherwise applyView would re-clamp a
// freshly fitted view and shift it off the fit position.
const VIEW_PAD = 70;
const view = { x: 0, y: 0, z: 1 };
// viewAdjusted separates a view the user chose from one a panel placed. Pan
// (mouse/touch), arrow keys, wheel, the double-click reset and every zoombar
// button set it; fitContent clears it whenever an automatic fit runs (initial
// load, library open, node pick, configuration switch). closeDrawer reads it to
// decide between refitting and clamping.
let viewAdjusted = false;
let world = null, canvas = null, zoomPct = null;
// Measured node height per node key, written by renderNodes; the || fallbacks
// cover the first frame, before any node has been laid out.
const NODE_H = {};
// Insets of the two overlay panels, measured rather than assumed because both
// animate open and closed. The inspector takes canvas width only on desktop —
// below the 760px breakpoint style.css turns it into a bottom sheet — while the
// drawer always overlays the canvas from the left.
function inspectorInset() {
	return window.innerWidth > 760 && $("#insp").classList.contains("open") ? 320 : 0;
}
function drawerInset() {
	return $("#drawer").classList.contains("open") ? $("#drawer").offsetWidth : 0;
}
// contentBox is the graph's bounding box in world coordinates: node extents
// plus 40px on each side, so the outer cards keep breathing space inside the
// framed area.
function contentBox() {
	const g = graph;
	return {
		x0: Math.min(...g.nodes.map(n => n.x)) - 40, x1: Math.max(...g.nodes.map(n => n.x + NODE_W)) + 40,
		y0: Math.min(...g.nodes.map(n => n.y)) - 40, y1: Math.max(...g.nodes.map(n => n.y + (NODE_H[n.key] || 96))) + 40,
	};
}
// rawView writes the view as it stands, without the boundary check. fitAll
// needs that: the overview deliberately frames content wider than the band,
// which applyView would re-centre and thereby undo.
function rawView() {
	world.style.transform = `translate(${view.x}px,${view.y}px) scale(${view.z})`;
	if (zoomPct) {
		zoomPct.textContent = Math.round(view.z * 100) + "%";
	}
}
// applyView keeps the content inside the visible canvas band [L, L+W]: the
// drawer overlays the canvas from the left, so the band origin is its width,
// and the inspector overlays the right edge, so W already subtracts it. With
// the content spanning [cx0*z, cx1*z] canvas px and a translation view.x, the
// two pad constraints are
//   view.x <= L + W - VIEW_PAD - cx1*z   right edge one pad short of L+W
//   view.x >= L + VIEW_PAD - cx0*z       left edge one pad inside L
// i.e. lx = [right-most, left-most] placement. lx[0] > lx[1] means the content
// is narrower than the band, no placement satisfies both, and that axis is
// centred instead; otherwise view.x is clamped into [lx[0], lx[1]] so a wider
// axis can never be panned out of the band. view.y repeats the derivation
// without insets.
function applyView() {
	if (!graph.nodes.length) {
		return;
	}
	const L = drawerInset(), W = canvas.clientWidth - inspectorInset() - L, H = canvas.clientHeight;
	const { x0: cx0, x1: cx1, y0: cy0, y1: cy1 } = contentBox();
	const z = view.z;
	const lx = [L + W - VIEW_PAD - cx1 * z, L + VIEW_PAD - cx0 * z], ly = [H - VIEW_PAD - cy1 * z, VIEW_PAD - cy0 * z];
	view.x = lx[0] > lx[1] ? L + (W - (cx0 + cx1) * z) / 2 : Math.min(lx[1], Math.max(lx[0], view.x));
	view.y = ly[0] > ly[1] ? (H - (cy0 + cy1) * z) / 2 : Math.min(ly[1], Math.max(ly[0], view.y));
	rawView();
}
// fitContent places the graph for an automatic fit. inset is the inspector
// width the caller wants excluded from the band; the drawer inset is measured
// live because the drawer animates.
function fitContent(inset) {
	const L = drawerInset(), W = canvas.clientWidth - inset - L, H = canvas.clientHeight, m = 30, g = graph;
	if (!g.nodes.length) {
		return;
	}
	viewAdjusted = false;
	const { x0: cx0, x1: cx1, y0: cy0, y1: cy1 } = contentBox();
	// Fit never zooms in past 1 nor drops below the readability floor. When
	// the graph still overflows at that floor the clicked node stays in
	// view; otherwise each overflowing axis pins its start edge to the
	// margin so reading order begins at the first column.
	const nz = Math.max(FIT_MIN, Math.min(1, (W - 2 * m) / (cx1 - cx0), (H - 2 * m) / (cy1 - cy0)));
	const sx0 = view.x + cx0 * view.z, sx1 = view.x + cx1 * view.z, sy0 = view.y + cy0 * view.z, sy1 = view.y + cy1 * view.z;
	// Already inside the margins at the wanted scale: leave the view untouched,
	// so re-picking a node or re-opening a panel does not re-animate and jump a
	// view that is still valid.
	if (sx0 >= m && sx1 <= W - m && sy0 >= m && sy1 <= H - m && Math.abs(nz - view.z) < 0.01) {
		return;
	}
	view.z = nz;
	const clicked = selKey && g.nodes.find(n => n.key === selKey);
	if (clicked && ((cx1 - cx0) * nz > W - 2 * m || (cy1 - cy0) * nz > H - 2 * m)) {
		// Overflowing even at the floor: centre on the clicked instance rather
		// than an edge, so the box a repeated responsibility was picked from
		// stays on screen.
		view.x = L + W / 2 - (clicked.x + NODE_W / 2) * nz;
		view.y = H / 2 - (clicked.y + (NODE_H[clicked.key] || 96) / 2) * nz;
	} else {
		view.x = (cx1 - cx0) * nz > W - 2 * m ? L + m - cx0 * nz : L + (W - (cx0 + cx1) * nz) / 2;
		view.y = (cy1 - cy0) * nz > H - 2 * m ? m - cy0 * nz : (H - (cy0 + cy1) * nz) / 2;
	}
	world.classList.add("anim");
	applyView();
	setTimeout(() => world.classList.remove("anim"), 300);
}
// Zoom keeps the point at the centre of the visible canvas band fixed. For a
// canvas point p the world point under it is (p - view.x) / view.z, so holding
// p still across the scale change gives view.x' = p - (p - view.x) * z' / z.
// p is the band centre L + W/2 horizontally — not the canvas centre once a
// side panel is open — and H/2 vertically. z is clamped first so a press at the
// limit is a no-op instead of a rounding drift.
function zoomTo(z) {
	const L = drawerInset(), W = canvas.clientWidth - inspectorInset() - L, H = canvas.clientHeight;
	const mx = L + W / 2, my = H / 2;
	z = Math.min(ZMAX, Math.max(ZMIN, z));
	view.x = mx - (mx - view.x) * z / view.z;
	view.y = my - (my - view.y) * z / view.z;
	view.z = z;
	applyView();
}
// The overview frames the whole graph and may go below FIT_MIN; the ordinary
// fit (fitContent) keeps its readability floor. 80px is the total slack (40 per
// side), the scale is clamped to [ZMIN, 1], and the result goes through
// rawView: showing content wider than the band is the point, so applyView's pad
// boundary must not pull it back. The zoombar marks this as a user view, so
// closing the drawer later only clamps it instead of refitting.
function fitAll() {
	const g = graph;
	if (!g.nodes.length) {
		return;
	}
	const L = drawerInset(), W = canvas.clientWidth - inspectorInset() - L, H = canvas.clientHeight;
	const { x0, x1, y0, y1 } = contentBox();
	const z = Math.max(ZMIN, Math.min(1, (W - 80) / (x1 - x0), (H - 80) / (y1 - y0)));
	view.z = z;
	view.x = L + (W - (x0 + x1) * z) / 2;
	view.y = (H - (y0 + y1) * z) / 2;
	world.classList.add("anim");
	rawView();
	setTimeout(() => world.classList.remove("anim"), 300);
}
// − / percentage / ＋ / 适应, laid over the canvas; style.css shifts it left
// while the inspector is open. Every button marks the view as user-chosen. −
// and ＋ step the scale by 1/1.15 and 1.15 around the band centre (zoomTo), the
// percentage returns to 1, and 适应 switches to the whole-graph overview, which
// has no single anchor point.
function buildZoomBar() {
	const bar = el("div", "zoombar");
	const button = (act, cls, text, title) => {
		const b = el("button", cls, text);
		b.type = "button";
		b.dataset.z = act;
		b.title = title;
		b.onclick = () => {
			viewAdjusted = true;
			act === "fit" ? fitAll() : zoomTo(act === "pct" ? 1 : act === "in" ? view.z * 1.15 : view.z / 1.15);
		};
		return b;
	};
	bar.appendChild(button("out", "", "−", "缩小"));
	zoomPct = button("pct", "pct", "100%", "回到 100%");
	bar.appendChild(zoomPct);
	bar.appendChild(button("in", "", "＋", "放大"));
	bar.appendChild(button("fit", "", "适应", "全览整张流程图"));
	canvas.appendChild(bar);
	zoomPct.textContent = Math.round(view.z * 100) + "%";
}
let panning = false, px = 0, py = 0, moved = 0;
{
world = $("#world");
canvas = $("#canvas");
buildZoomBar();
// Overlay chrome (node cards, legend, zoom control) handles its own pointer
// events, so a pan, a zoom or the blank-click clear starts only on the canvas
// background.
const overChrome = t => !!(t.closest && t.closest(".node,.legend,.zoombar"));
// Panning accumulates pointer deltas into the view and ends every move in
// applyView, so the boundary applies continuously: a large drag stops at it
// instead of banking invisible translation. moved distinguishes a drag from a
// click, which clears the selection.
canvas.addEventListener("mousedown", e => {
	if (overChrome(e.target)) {
		return;
	}
	panning = true;
	moved = 0;
	px = e.clientX;
	py = e.clientY;
	canvas.classList.add("panning");
});
window.addEventListener("mousemove", e => {
	if (!panning) {
		return;
	}
	view.x += e.clientX - px;
	view.y += e.clientY - py;
	moved += Math.abs(e.clientX - px) + Math.abs(e.clientY - py);
	px = e.clientX;
	py = e.clientY;
	viewAdjusted = true;
	applyView();
});
window.addEventListener("mouseup", () => {
	panning = false;
	canvas.classList.remove("panning");
});
canvas.addEventListener("touchstart", e => {
	if (overChrome(e.target)) {
		return;
	}
	const t = e.touches[0];
	panning = true;
	moved = 0;
	px = t.clientX;
	py = t.clientY;
}, { passive: true });
canvas.addEventListener("touchmove", e => {
	if (!panning) {
		return;
	}
	const t = e.touches[0];
	view.x += t.clientX - px;
	view.y += t.clientY - py;
	moved += Math.abs(t.clientX - px) + Math.abs(t.clientY - py);
	px = t.clientX;
	py = t.clientY;
	viewAdjusted = true;
	applyView();
}, { passive: true });
canvas.addEventListener("touchend", () => {
	panning = false;
});
canvas.addEventListener("click", e => {
	if (moved > 4) {
		return;
	}
	if (overChrome(e.target)) {
		return;
	}
	if (!selKey) {
		return;
	}
	sel = null;
	selKey = null;
	render();
});
canvas.addEventListener("dblclick", e => {
	if (overChrome(e.target)) {
		return;
	}
	view.x = view.y = 0;
	view.z = 1;
	viewAdjusted = true;
	world.classList.add("anim");
	applyView();
	setTimeout(() => world.classList.remove("anim"), 300);
});
// Wheel zoom keeps the pointer as its fixed point: mx/my are the cursor in
// canvas coordinates and the same p - (p - x) * z'/z transform leaves the world
// point under the cursor standing still while the scale steps by 1.12.
canvas.addEventListener("wheel", e => {
	if (overChrome(e.target)) {
		return;
	}
	e.preventDefault();
	const r = canvas.getBoundingClientRect(), mx = e.clientX - r.left, my = e.clientY - r.top;
	const nz = Math.min(ZMAX, Math.max(ZMIN, view.z * (e.deltaY < 0 ? 1.12 : 1 / 1.12)));
	view.x = mx - (mx - view.x) * nz / view.z;
	view.y = my - (my - view.y) * nz / view.z;
	view.z = nz;
	viewAdjusted = true;
	applyView();
}, { passive: false });
document.addEventListener("keydown", e => {
	if (e.key === "Escape") {
		if (!$("#reviewPanel").hidden) {
			closeReview();
			return;
		}
		if (!$("#requirementPanel").hidden) {
			closeRequirement();
			return;
		}
		if ($("#drawer").classList.contains("open")) {
			closeDrawer();
			return;
		}
		if ($("#banner").classList.contains("show")) {
			$("#banner").classList.remove("show");
			return;
		}
		if (selKey) {
			sel = null;
			selKey = null;
			render();
		}
		return;
	}
	if (e.target.closest("input,select,textarea,#requirementPanel,#reviewPanel")) {
		return;
	}
	// Arrow keys pan by 40px steps. The delta is expressed as content movement,
	// so left and up (which reveal content from those sides) carry positive
	// deltas.
	const k = { ArrowLeft: [40, 0], ArrowRight: [-40, 0], ArrowUp: [0, 40], ArrowDown: [0, -40] }[e.key];
	if (!k) {
		return;
	}
	e.preventDefault();
	view.x += k[0];
	view.y += k[1];
	viewAdjusted = true;
	applyView();
});
}

// ---------- node rendering ----------
let graph = { nodes: [], edges: [], groups: [] };
function nodeStatusClass(resp, gateStatus, preview, batch) {
	if (preview) {
		return "";
	}
	if (gateStatus !== undefined) {
		return gateStatus === "RUNNING" ? " running" : gateStatus === "PASS" || gateStatus === "NOT_APPLICABLE" ? " done" : gateStatus === "FAIL" ? " failed" : "";
	}
	if (batch) {
		return batch.running ? " running" : batch.status === "TERMINAL" ? " done" : batch.waitingReason ? " waiting" : "";
	}
	const st = nodeState(resp);
	if (!st) {
		return "";
	}
	if (st.running) {
		return " running";
	}
	if (st.completed || st.bypassed) {
		return " done";
	}
	if (st.waiting) {
		return " waiting";
	}
	return "";
}
function nodeStatusText(resp, gateStatus, preview, batch) {
	if (preview) {
		return null;
	}
	if (gateStatus !== undefined) {
		return { DISABLED: "未启用", NOT_APPLICABLE: "不适用", QUEUED: "待验证", RUNNING: "运行中", PASS: "已通过", FAIL: "未通过" }[gateStatus] || "";
	}
	if (batch) {
		return batch.running ? "运行中" : batch.waitingReason ? "等待" : ({ QUEUED: "待执行", ISSUED: "已派发", TERMINAL: "已完成" }[batch.status] || "");
	}
	const st = nodeState(resp);
	if (!st) {
		return null;
	}
	if (st.running) {
		return "运行中";
	}
	if (st.closing) {
		return "关闭中";
	}
	if (st.completed) {
		return "已完成";
	}
	if (st.bypassed) {
		return "已越过";
	}
	if (st.waiting) {
		return st.waitingReason;
	}
	return "";
}
// The graph DOM rebuilds only when its rendered content changes, so the flow
// animation, hover and focus survive the 2s poll untouched. The signature must
// therefore name every input renderNodes() reads: node identity, label,
// subtitle, op/terminal flags and position, the lane groups, the edge list, the
// selection, and per configurable node its status class, status text, enabled
// flag and execution choice. An input missing here renders once and then sticks
// with stale content until some other field happens to change.
let nodesSig = "";
function nodesSignature() {
	return JSON.stringify([
		graph.nodes.map(n => [n.key, n.resp, n.label, n.sub, n.op, n.terminal, n.preview, n.gateStatus, n.batch, n.planState, n.x, n.y]),
		graph.groups, graph.edges, sel, selKey,
		graph.nodes.map(n => n.op ? null : [nodeStatusClass(n.resp, n.gateStatus, n.preview, n.batch), nodeStatusText(n.resp, n.gateStatus, n.preview, n.batch), nodeEnabled(n.resp), execOf(work, n.resp)]),
	]);
}
// renderNodes rebuilds the graph model on every render and compares only the
// rendered-content signature; prev is the per-responsibility snapshot taken by
// the last render (lastSigs), used to flash a node whose enabled flag or
// execution choice changed.
function renderNodes(prev) {
	graph = buildGraph();
	const sig = nodesSignature();
	if (sig === nodesSig) {
		return;
	}
	nodesSig = sig;
	world.querySelectorAll(".node,.group").forEach(n => n.remove());
	for (const grp of graph.groups || []) {
		const g = el("div", "group", grp.label);
		Object.assign(g.style, { left: grp.x + "px", top: grp.y + "px", width: grp.w + "px", height: grp.h + "px" });
		world.appendChild(g);
	}
	for (const n of graph.nodes) {
		// Class order mirrors style.css .node rules. op/terminal come from the
		// graph node itself; a configurable node adds its runtime status
		// (running/done) and the disabled mirror of nodeEnabled. sel is keyed by
		// responsibility, so every repeated instance of the selected responsibility
		// highlights. An op node never takes disabled: it has no configuration to
		// switch off, and its resp is empty.
		const e = el("div", "node" + (n.op ? " op" : "") + (n.terminal ? " terminal" : "") + (n.op ? "" : nodeStatusClass(n.resp, n.gateStatus, n.preview, n.batch))
			+ (n.resp && !nodeEnabled(n.resp) ? " disabled" : "") + (selKey === n.key || n.resp && sel === n.resp ? " sel" : ""));
		e.style.left = n.x + "px";
		e.style.top = n.y + "px";
		e.dataset.key = n.key;
		if (n.resp) {
			e.dataset.resp = n.resp;
		}
		e.tabIndex = 0;
		e.setAttribute("role", "button");
		e.setAttribute("aria-label", n.label);
		const meta = RESP.find(r => r.id === n.resp);
		if (meta && meta.warning) {
			e.title = meta.warning;
		}
		// Title and status share one header row (.head > .t + .st): a long label
		// wraps inside its own column instead of running under the status pill.
		// Configurable nodes show selection unless a runtime status applies.
		const status = n.op ? "" : nodeStatusText(n.resp, n.gateStatus, n.preview, n.batch) || (nodeEnabled(n.resp) ? "已选择" : "未选择");
		const head = el("div", "head");
		head.appendChild(el("div", "t", n.label));
		if (status) {
			head.appendChild(el("div", "st", status));
		}
		e.appendChild(head);
		const ex = n.resp ? execOf(work, n.resp) : {};
		if (n.sub) {
			e.appendChild(el("div", "d", n.sub));
		}
		if (n.batch) {
			const delivery = el("div", "delivery", n.batch.deliverable || "");
			delivery.title = n.batch.deliverable || "";
			e.appendChild(delivery);
			if (n.batch.checkpoint) {
				e.appendChild(el("div", "shared", "检查点第 " + n.batch.checkpoint + " 段"));
			}
		}
		if (n.key.startsWith("sl-dev-") || n.key.startsWith("sl-gate-") || n.key.startsWith("sl-batch-gate-") || n.key.startsWith("n-gate-") || n.key.startsWith("n-dev-") && graph.nodes.filter(x => x.resp === "development").length > 1) {
			e.appendChild(el("div", "shared", "共享「" + (LABEL[n.resp] || "") + "」配置"));
		}
		if (n.key.startsWith("m-qa")) {
			e.appendChild(el("div", "shared", "随「" + LABEL[n.resp] + "」配置"));
		}
		if (n.resp && nodeEnabled(n.resp)) {
			const chips = el("div", "exec");
			if (ex.provider) {
				chips.appendChild(el("span", "chip p", ex.provider));
			}
			if (ex.model) {
				chips.appendChild(el("span", "chip", ex.model));
			}
			if (ex.reasoningEffort) {
				chips.appendChild(el("span", "chip", ex.reasoningEffort));
			}
			if (chips.childNodes.length) {
				e.appendChild(chips);
			}
		}
		// The clicked graph identity selects the information shown; only resp
		// selects shared configuration. Fit measures the opened inspector inset.
		const pick = ev => {
			ev.stopPropagation();
			const was = $("#insp").classList.contains("open");
			sel = n.resp || null;
			selKey = n.key;
			render();
			fitContent(inspectorInset());
			if (was) {
				$("#insp").classList.remove("swap");
				void $("#insp").offsetWidth;
				$("#insp").classList.add("swap");
			}
			if (ev.type === "keydown") {
				[...world.querySelectorAll(".node")].find(node => node.dataset.key === n.key)?.focus({ preventScroll: true });
			}
		};
		e.onclick = pick;
		e.onkeydown = ev => {
			if (ev.key === "Enter" || ev.key === " ") {
				ev.preventDefault();
				pick(ev);
			}
		};
		if (n.resp && prev && prev[n.resp] && JSON.stringify(prev[n.resp]) !== JSON.stringify(nodeSig(n.resp))) {
			e.classList.add("flash");
		}
		world.appendChild(e);
		NODE_H[n.key] = e.offsetHeight;
	}
	drawEdges();
}
function nodeSig(resp) {
	return { on: nodeEnabled(resp), ex: execOf(work, resp) };
}
// anchor returns the attach point of one node box side in world coordinates:
// r/l sit at mid-height, t/b at mid-width. The height is the measured NODE_H
// from the last render, with a placeholder before the first layout.
function anchor(key, side) {
	const n = graph.nodes.find(n => n.key === key);
	const h = NODE_H[key] || 90;
	return side === "r" ? [n.x + NODE_W, n.y + h / 2] : side === "l" ? [n.x, n.y + h / 2] : side === "b" ? [n.x + NODE_W / 2, n.y + h] : [n.x + NODE_W / 2, n.y];
}
// Every connection is an animated dashed line layered by meaning: ordinary
// flow, dimmed closed/bypass links, the amber repair cycle (.loop, drawn by
// drawRepairLoops), the teal seal link, and links touching a running (green,
// fast) or selected (blue) node.
// The base layer is decided from the edge itself: seal-edge when it enters the
// seal node, off when either endpoint is a switched-off responsibility, flow
// otherwise. The hot layer is read back from the rendered node DOM (.running /
// .sel classes joined through data-key), so the links always agree with the
// cards; hot() emits at most one of the two and tests running first, so a link
// touching both kinds of node keeps the running highlight.
function drawEdges() {
	const svg = $("#edges");
	svg.querySelectorAll("path,.loop-label").forEach(p => p.remove());
	const add = (d, cls, marker) => {
		const p = document.createElementNS(SVG_NS, "path");
		p.setAttribute("d", d);
		p.setAttribute("class", "edge " + cls);
		p.setAttribute("marker-end", marker);
		svg.appendChild(p);
		return p;
	};
	const running = new Set([...world.querySelectorAll(".node.running")].map(n => n.dataset.key));
	const selected = new Set([...world.querySelectorAll(".node.sel")].map(n => n.dataset.key));
	const hot = (a, b) => running.has(a) || running.has(b) ? " hot-run" : selected.has(a) || selected.has(b) ? " hot-sel" : "";
	const loops = [];
	for (const e of graph.edges) {
		const na = graph.nodes.find(n => n.key === e.a), nb = graph.nodes.find(n => n.key === e.b);
		if (!na || !nb) {
			continue;
		}
		if (e.cls === "loop") {
			loops.push(e);
			continue;
		}
		const [x1, y1] = anchor(e.a, "r"), [x2, y2] = anchor(e.b, "l");
		const mx = (x1 + x2) / 2;
		const off = (na.resp && !nodeEnabled(na.resp)) || (nb.resp && !nodeEnabled(nb.resp));
		const seal = e.b === "v-seal";
		add(`M${x1},${y1} C${mx},${y1} ${mx},${y2} ${x2},${y2}`,
			(seal ? "seal-edge" : off ? "off" : "flow") + hot(e.a, e.b), seal ? "url(#arrSeal)" : "url(#arr)");
	}
	for (const n of graph.nodes) {
		if (!n.resp || nodeEnabled(n.resp)) {
			continue;
		}
		// A switched-off responsibility is stepped over, not disconnected: one
		// dimmed bypass arc joins each of its predecessors to each of its
		// successors, arcing above the card (control points at n.y - 70) so the
		// chain still reads left to right.
		const ins = graph.edges.filter(e => e.b === n.key).map(e => e.a);
		const outs = graph.edges.filter(e => e.a === n.key).map(e => e.b);
		for (const a of ins) {
			for (const b of outs) {
				const [x1, y1] = anchor(a, "r"), [x2, y2] = anchor(b, "l");
				add(`M${x1},${y1} C${x1 + 70},${n.y - 70} ${x2 - 70},${n.y - 70} ${x2},${y2}`, "bypass" + hot(a, b), "url(#arrB)");
			}
		}
	}
	drawRepairLoops(svg, loops, add);
}
// A repair run reruns verification. Drawing that as one return manifold under
// the verification column keeps the loop out of the node boxes: the line
// leaves the repair node's bottom, runs below every node, then enters each
// verification node's bottom with an upward arrow.
//
// Geometry in world px, per verification head (heads sorted top to bottom):
//   sy      repair's bottom edge: the single shared departure line
//   bottom  the lowest bottom edge of repair and heads; every horizontal run
//           stays below it, so no run can cross a card
//   trackY  bottom + 56 + (n-1-i) * 18: one track per head, the topmost head
//           taking the deepest one, so the horizontal runs nest instead of
//           coinciding on one line
//   sx      repair.x + min(150, 54 + i * 36): staggered departures along the
//           repair bottom keep the vertical drops apart
//   railX   head.x + NODE_W + 26 + i * 16: the vertical rail just right of the
//           head card, one 16px further per index so the rails nest as well;
//           with the three heads this graph has, the 26 + 2*16 worst case stays
//           left of the repair column, which is 1.45 * X = 362.5px away
//   cr = 10 corner radius: each segment stops cr short of a corner and a
//           quadratic with the corner as control point rounds it, so the
//           manifold reads as one line instead of overlapping right angles
//   drop = 16 the final approach: the line passes 16px under the head, turns
//           up and enters the head's bottom edge with its arrow pointing into it
//
// These loops cannot use the ordinary r→l anchors: a return edge from repair,
// which sits right of the verification column, would cross the card it targets
// and the column between them, whereas the manifold stays outside every box —
// the canvas probe samples the whole path length to hold that.
function drawRepairLoops(svg, loops, add) {
	const repair = graph.nodes.find(n => n.key === "v-repair");
	if (!repair || !loops.length) {
		return;
	}
	const heads = loops.map(e => graph.nodes.find(n => n.key === e.b)).filter(Boolean).sort((a, b) => a.y - b.y);
	if (!heads.length) {
		return;
	}
	const h = n => NODE_H[n.key] || 96;
	const sy = repair.y + h(repair);
	const bottom = Math.max(sy, ...heads.map(n => n.y + h(n)));
	const cr = 10, drop = 16;
	heads.forEach((head, i) => {
		const sx = repair.x + Math.min(150, 54 + i * 36);
		const railX = head.x + NODE_W + 26 + i * 16;
		const hx = head.x + NODE_W / 2, hb = head.y + h(head);
		const trackY = bottom + 56 + (heads.length - 1 - i) * 18;
		// One path per head: down from the repair bottom, round the corner onto
		// its own track toward the verification column, up the rail, left to the
		// head's centre line and straight up into its underside.
		const d = [
			`M ${sx} ${sy}`,
			`V ${trackY - cr}`,
			`Q ${sx} ${trackY} ${sx - cr} ${trackY}`,
			`H ${railX + cr}`,
			`Q ${railX} ${trackY} ${railX} ${trackY - cr}`,
			`V ${hb + drop + cr}`,
			`Q ${railX} ${hb + drop} ${railX - cr} ${hb + drop}`,
			`H ${hx + cr}`,
			`Q ${hx} ${hb + drop} ${hx} ${hb + drop - cr}`,
			`V ${hb}`,
		].join(" ");
		const p = add(d, "loop", "url(#arrLoop)");
		const title = document.createElementNS(SVG_NS, "title");
		title.textContent = "返修后重新验证：" + head.label;
		p.appendChild(title);
	});
	const middle = heads[Math.floor(heads.length / 2)];
	// The caption sits under the middle head, 20px below the deepest track, so it
	// touches neither a rail nor a node box.
	const label = document.createElementNS(SVG_NS, "text");
	label.setAttribute("class", "loop-label");
	label.setAttribute("text-anchor", "middle");
	label.setAttribute("x", String(middle.x + NODE_W / 2));
	label.setAttribute("y", String(bottom + 56 + (heads.length - 1) * 18 + 20));
	label.textContent = "返修后重跑验证";
	svg.appendChild(label);
}

// ---------- inspector ----------
// The inspector rebuilds only when the inputs that govern it change, so an
// in-progress edit keeps its focus and caret across polls.
function inspectorInputs() {
	const node = graph.nodes.find(n => n.key === selKey);
	const st = nodeState(sel);
	const run = selectedRun();
	return structuredClone({
		content: {
			sel, editing,
			node: node ? [node.key, node.label, node.sub, node.op, node.terminal, node.batch, node.planState] : null,
			enabled: sel ? nodeEnabled(sel) : null,
			locked: !!st && !st.editable,
			st: st ? [st.completed, st.running, st.closing, st.bypassed, st.enabled] : null,
			bound: !!(run && editing === run.configuration),
			installed: executionInstalled(),
			round: sel ? roundOf(work, sel) : null,
			exec: sel ? execOf(work, sel) : null,
			optKey: [sigOptKey(), optCache[sigOptKey()] ? (optCache[sigOptKey()].error ? "err" : "ok") : "none"],
		},
		gates: sel === "gate" ? (gatesAll(work) ? "all" : work.gates) : null,
	});
}
const sameInputs = (a, b) => JSON.stringify(a) === JSON.stringify(b);
// Library answers follow the native input projection. A run keeps its frozen
// defaults for its lifetime, independently of workflow progress revisions.
function optionRun() {
	const run = selectedRun();
	return run && run.configuration === editing ? run : null;
}
function optKey(run, provider, model) {
	return JSON.stringify([run ? null : (state && state.executionContext) || "", run ? run.runId : null, provider || "", model || ""]);
}
function sigOptKey() {
	const ex = execOf(work, sel);
	return optKey(optionRun(), ex.provider, ex.model);
}
// Drafts and catalogues are inputs. inspShown records which inputs the mounted
// form reflects; focused controls can leave newer inputs pending.
async function renderInspector(force) {
	const i = $("#insp");
	const node = graph.nodes.find(n => n.key === selKey);
	if (!node) {
		i.classList.remove("open");
		inspShown = null;
		return;
	}
	const inputs = inspectorInputs();
	if (patchInspector(i, inputs, force)) {
		await buildInspector(i, node, inputs);
	}
}

// patchInspector brings the mounted form, and inspShown with it, up to inputs
// in place; it returns true when the form has to be rebuilt instead. A focused
// edit keeps the form.
function patchInspector(i, inputs, force) {
	const wanted = inputs.content;
	const rendered = inspShown, displayed = rendered && rendered.content;
	const focused = i.contains(document.activeElement) && document.activeElement.matches("input,select,textarea");
	const field = focused && document.activeElement.dataset.f;
	const fieldValue = view => {
		const choice = view && view.exec || {};
		if (field === "round") {
			return String(view && view.round);
		}
		if (field === "provider" || field === "model") {
			return choice[field] || "";
		}
		if (field && field.startsWith("exec:")) {
			return choice[field.slice(5)] || "";
		}
		if (field && field.startsWith("option:")) {
			return (choice.options || {})[field.slice(7)] || "";
		}
	};
	const uncommitted = fieldValue(wanted) !== undefined && document.activeElement.value !== fieldValue(wanted) && document.activeElement.value !== fieldValue(displayed);
	let draftChanged = false;
	const sameNode = displayed && displayed.sel === wanted.sel && displayed.node && displayed.node[0] === wanted.node[0];
	if (sameNode) {
		// Lock attributes follow current node state on every rendering path.
		const gatesUnavailable = !i.querySelector('input[data-f^="gate:"]');
		i.querySelectorAll("input,select,textarea,button").forEach(c => {
			if (!c.classList.contains("iconbtn") && !c.classList.contains("gbtn") && !c.classList.contains("gnew")) {
				c.disabled = wanted.locked || c.getAttribute("aria-busy") === "true" || c.dataset.f === "gates:all" && gatesUnavailable || c.dataset.f === "enabled" && saving;
			}
		});
	}
	if (sameNode && !force && sel && (displayed.editing === wanted.editing || focused)) {
		const oldExec = displayed.exec || {}, nextExec = wanted.exec || {};
		const execChanged = !sameInputs(oldExec, nextExec);
		draftChanged = execChanged || displayed.enabled !== wanted.enabled || displayed.round !== wanted.round;
		const from = oldExec.provider !== nextExec.provider ? "model" : oldExec.model !== nextExec.model ? "effort" : "";
		const target = i.querySelector("[data-execution-fields]");
		const directoryChanged = !sameInputs(displayed.optKey, wanted.optKey);
		const sameKey = displayed.optKey[0] === wanted.optKey[0];
		// A current tuple's reply fills its dependencies even while an upstream
		// select is focused. External native-context changes wait for that edit.
		if (target && !uncommitted && (execChanged || directoryChanged && sameKey && !optInflight[wanted.optKey[0]])) {
			const meta = RESP.find(n => n.id === sel);
			const applied = renderExecFields(i, meta, wanted.locked, editing, inspGen, { wrap: target, from: from || "effort" });
			if (applied) {
				inspShown = { ...rendered, content: { ...displayed, ...applied } };
			}
			return false;
		}
		const enabled = i.querySelector('[data-f="enabled"]');
		if (enabled) {
			enabled.classList.toggle("on", wanted.enabled);
			if (sel === "gate") {
				renderGateEnabledInformation(i.querySelector(".gate-picker"));
			}
			displayed.enabled = wanted.enabled;
		}
		const round = i.querySelector('[data-f="round"]');
		if (round && displayed.round !== wanted.round && !(uncommitted && document.activeElement === round)) {
			round.value = wanted.round;
			displayed.round = wanted.round;
		}
		const gates = [...i.querySelectorAll('input[data-f^="gate:"]')];
		if (gates.length) {
			for (const cb of gates) {
				cb.checked = gatesAll(work) || work.gates.includes(cb.dataset.f.slice(5));
			}
			const all = i.querySelector('[data-f="gates:all"]'), count = gates.filter(cb => cb.checked).length;
			all.checked = count === gates.length;
			all.indeterminate = count > 0 && count < gates.length;
			rendered.gates = inputs.gates;
		}
		if (sameKey && optInflight[wanted.optKey[0]] && displayed.optKey[1] !== "none" && !from) {
			return false;
		}
	}
	if (i.classList.contains("open") && sameInputs(wanted, displayed) && !force) {
		return false;
	}
	return !(focused && sameNode && !force && (!draftChanged || uncommitted));
}

// buildInspector mounts the form for the selected node from scratch.
async function buildInspector(i, node, inputs) {
	const wanted = inputs.content;
	// The focused field's identity is captured so the rebuilt form can put
	// focus back on the matching control.
	const focusKey = i.contains(document.activeElement) && document.activeElement.dataset ? (document.activeElement.dataset.f || null) : null;
	const focusProgram = focusKey === "program-path" && document.activeElement.closest("[data-program]")?.dataset.program;
	const gen = ++inspGen;
	i.classList.add("open");
	const meta = RESP.find(n => n.id === sel);
	const st = nodeState(sel);
	const locked = !meta || !!st && !st.editable;
	const run = selectedRun();
	const bound = !!(run && editing === run.configuration);
	i.classList.toggle("locked", locked);
	i.textContent = "";
	const head = el("div", "");
	head.style.cssText = "display:flex;align-items:flex-start;justify-content:space-between";
	const hd = el("div");
	hd.appendChild(el("h3", "", node.label));
	if (meta && node.label !== meta.t) {
		hd.appendChild(el("div", "sub", "共享「" + meta.t + "」配置"));
	}
	if (node.sub || meta?.d) {
		hd.appendChild(el("div", "sub", node.sub || meta.d));
	}
	const x = el("button", "iconbtn", "✕");
	x.style.padding = "4px 9px";
	x.title = "收起面板（Esc）";
	x.onclick = () => {
		sel = null;
		selKey = null;
		render();
	};
	head.appendChild(hd);
	head.appendChild(x);
	i.appendChild(head);
	if (node.batch) {
		const details = el("section", "unit-plan");
		details.appendChild(el("h4", "", node.planState));
		const field = (label, value) => {
			if (value) {
				details.appendChild(el("p", "", label + "：" + value));
			}
		};
		field("交付", node.batch.deliverable);
		for (const task of node.batch.subtasks || []) {
			field("子任务", task.description);
		}
		field("负责验收条件", (node.batch.requirementPoints || []).join("、"));
		field("工作区", node.batch.ownerDisplayName);
		field("工作区依据", node.batch.contextCost);
		field("依赖", (node.batch.dependsOn || []).join("、") || "无前置单元");
		field("可并行", (node.batch.parallelWith || []).join("、") ? node.batch.parallelWith.join("、") + "（可并行，仍受容量、工作区和检查点分段约束）" : "无独立并行单元");
		if (node.batch.checkpoint) {
			field("检查点分段", "第 " + node.batch.checkpoint + " 段");
		}
		field("等待原因", node.batch.waitingReason);
		i.appendChild(details);
	}
	if (!meta) {
		i.appendChild(el("div", "lockmsg", "此节点由工作流程序执行；此处仅供查看，不提供配置或执行操作。"));
		inspShown = inputs;
		return;
	}
	if (st && (st.completed || st.bypassed)) {
		const lm = el("div", "lockmsg");
		lm.innerHTML = "<b>这个节点已经结束，不能在面板里修改。</b><br>如需回退，请在对话里向代理提出（reset 或需求变更需确认）。";
		i.appendChild(lm);
	} else if (st && st.running) {
		const lm = el("div", "lockmsg");
		lm.innerHTML = "这个节点正在执行。<b>当前调用按原配置跑完</b>；保存后的修改从下一次派发开始生效。";
		i.appendChild(lm);
	} else if (st && st.closing) {
		i.appendChild(el("div", "lockmsg", "这个节点正在关闭：已领取的调用按原配置跑完后才真正关闭。"));
	}
	if (!bound && run) {
		i.appendChild(el("div", "lockmsg", `正在编辑「${editing}」，与选中 run 绑定的「${run.configuration}」不同；保存不影响该 run。`));
	}
	if (meta.warning) {
		i.appendChild(el("div", "lockmsg warning", meta.warning));
	}
	if (meta.switchless) {
		i.appendChild(el("div", "hint", meta.d));
	} else {
		const sw = el("div", "switch");
		sw.appendChild(el("span", "", "启用这个节点"));
		const tg = el("button", "tg" + (nodeEnabled(sel) ? " on" : ""));
		tg.disabled = locked || saving;
		tg.dataset.f = "enabled";
		tg.onclick = () => toggleDraftNode(meta.id);
		sw.appendChild(tg);
		i.appendChild(sw);
	}
	const selAtStart = sel, editingAtStart = editing;
	const applied = renderExecFields(i, meta, locked, editingAtStart, gen);
	if (gen !== inspGen || sel !== selAtStart || editing !== editingAtStart) {
		return;
	} // a newer rebuild owns the form now
	if (meta.round) {
		const f = el("div", "field");
		f.appendChild(el("label", "", `自动轮数上限（${meta.rh}，1–64）`));
		const inp = document.createElement("input");
		inp.type = "number";
		inp.min = "1";
		inp.max = "64";
		inp.value = roundOf(work, sel);
		inp.disabled = locked;
		inp.dataset.f = "round";
		inp.onchange = () => {
			const v = Math.max(1, Math.min(64, parseInt(inp.value) || 3));
			inp.value = v;
			setRound(work, sel, v);
			change();
		};
		f.appendChild(inp);
		i.appendChild(f);
	}
	i.appendChild(el("div", "hint", locked ? "此节点由当前 run 锁定。" : "修改先存为草稿；保存后在下一次派发评估生效。"));
	inspShown = { content: { ...wanted, ...applied }, gates: null };
	if (focusKey) {
		const again = [...i.querySelectorAll("[data-f]")].find(c => c.dataset.f === focusKey && (!focusProgram || c.closest("[data-program]")?.dataset.program === focusProgram));
		if (again && !again.disabled) {
			again.focus();
		}
	}
	if (sel === "gate") {
		await renderGateField(i, locked, editingAtStart, gen);
		if (gen !== inspGen || sel !== "gate" || editing !== editingAtStart) {
			return;
		}
		// The independent gate field cannot acknowledge or replace execution
		// content that another render applied while its catalogue was loading.
		inspShown = { ...inspShown, gates: inspectorInputs().gates };
	}
}

// Execution options are remembered per [context, run, platform, model] key.
// The service owns catalogue freshness and shares native reads across models;
// the panel only avoids asking twice for one key. Late replies stay in their
// own entry; inspector generations decide whether a reply still owns the form.
const optCache = {};
const optInflight = {};
// Defaults never depend on a node; the shared query only requires one.
async function fetchOptions(provider, model, refresh, run) {
	const q = new URLSearchParams({ root: BOOT.root, node: "development", platform: provider || "", model: model || "", effort: "" });
	if (run) {
		q.set("runId", run.runId);
	}
	if (refresh) {
		q.set("refresh", "1");
	}
	return api.get("/api/execution-options?" + q);
}
function platformOptions(key = sigOptKey()) {
	return optCache[key];
}
async function queryOptions(key, run, force) {
	if (force) {
		delete optCache[key];
		delete optInflight[key];
	}
	if (optCache[key] !== undefined) {
		return optCache[key];
	}
	if (!optInflight[key]) {
		const [, , provider, model] = JSON.parse(key);
		const pending = fetchOptions(provider, model, !!force, run)
			.catch(e => ({ error: e.message }))
			.then(result => {
				if (optInflight[key] === pending) {
					optCache[key] = result;
					delete optInflight[key];
				}
				return result;
			});
		optInflight[key] = pending;
	}
	return optInflight[key];
}
async function optionsFor(force) {
	const key = sigOptKey(), editingName = editing, node = sel, run = optionRun();
	const seq = ++optSeq;
	const result = await queryOptions(key, run, force);
	if (seq !== optSeq || sel !== node || editing !== editingName || sigOptKey() !== key) {
		return optCache[sigOptKey()];
	}
	return result;
}
const optionsAccountHint = "如长时间无法获取，请检查该平台的账号登录与套餐状态";
// The empty effort value follows defaults without persisting a native value.
function fillEfforts(efforts, options, ex, locked) {
	const cat = (options && options.catalogue) || { models: [] };
	const nativeDefault = cat["default"] || {};
	const inherited = options?.inherited || {};
	const effModel = ex.model || inherited.model || nativeDefault.model || "";
	const modelEntry = (cat.models || []).find(m => m.value === effModel);
	const effList = (modelEntry && modelEntry.efforts) || [];
	const effDefault = inherited.reasoningEffort || nativeDefault.effort || (modelEntry && modelEntry.defaultEffort) || "";
	const choices = [["", "跟随默认" + (effDefault ? "（" + effDefault + "）" : "")], ...effList.map(e => [e, e])];
	for (const [value, label] of choices) {
		const b = el("button", value === (ex.reasoningEffort || "") ? "on" : "", label);
		b.dataset.e = value;
		b.dataset.f = "effort";
		b.type = "button";
		b.disabled = locked;
		b.onclick = () => {
			setExec(work, sel, { reasoningEffort: value });
			change();
		};
		efforts.appendChild(b);
	}
	if (!effList.length) {
		efforts.appendChild(el("span", "hint", "该平台未报告强度档"));
	}
}
function executionInstalled() {
	return (optionRun() || state || {}).installed;
}
// modelText names a catalogue model by the platform's label, adding the model
// it stands for when no word of the label appears in it (an alias such as a
// recommended default, or a translated name).
function modelText(m) {
	if (!m.label) {
		return m.value;
	}
	const value = String(m.value || "").toLowerCase();
	const words = m.label.toLowerCase().match(/[a-z][a-z0-9]{2,}/g) || [];
	return words.some(word => value.includes(word)) ? m.label : m.label + " · " + m.value;
}
// platformOption renders one platform entry; a platform whose executable the
// backend could not resolve is marked 未识别 and cannot be picked.
function platformOption(p, selected) {
	const unrecognized = executionInstalled()?.[p] === false;
	const o = new Option(unrecognized ? p + "（未识别）" : p, p, false, selected);
	if (unrecognized) {
		o.disabled = true;
		o.title = "未识别执行程序；请检查 PATH 或指定程序完整路径";
	}
	return o;
}
// Backend option errors carry internal framing: a RuntimeBlocked wrapper and
// a leading UPPER_SNAKE code. The display reason translates the code by its
// suffix class so no platform is special-cased; unknown shapes fall back.
function optionsErrorText(error) {
	const s = String(error || "").replace(/^RuntimeBlocked:\s*/, "");
	const code = ((/^([A-Z][A-Z0-9_]+):/).exec(s) || [])[1] || "";
	if (code === "UNREGISTERED_INSTALL") {
		return "运行时未登记安装";
	}
	if (code === "UNSUPPORTED_NATIVE_HOST") {
		return "该平台不支持原生执行通道";
	}
	if (code.endsWith("_UNAVAILABLE")) {
		return "平台可执行文件或脚本不可用";
	}
	if (code.endsWith("_CAPABILITY")) {
		return "平台能力不满足适配要求";
	}
	if (code.endsWith("_PROTOCOL")) {
		return "平台协议不匹配";
	}
	if (code.endsWith("_BINDING")) {
		return "会话绑定校验失败";
	}
	if (code.endsWith("_CONFIG")) {
		return "平台配置未生效";
	}
	return "平台选项查询失败";
}
// Keep the platform's original reason visible alongside its category.
function optionsErrorEl(error) {
	const lm = el("div", "lockmsg");
	lm.title = error;
	lm.appendChild(el("b", "", "暂取不到平台选项：" + optionsErrorText(error)));
	const reason = el("div", "", String(error || ""));
	reason.style.whiteSpace = "pre-wrap";
	reason.style.overflowWrap = "anywhere";
	lm.appendChild(reason);
	lm.appendChild(el("div", "", "可手工填写平台/模型/强度（原生值）。"));
	return lm;
}
function renderExecutionProgramSetting(parent) {
	const programs = ((state && state.executionPrograms) || []).filter(program => executionInstalled()?.[program.platform] === false);
	if (!programs.length) {
		return;
	}
	const region = el("div");
	region.dataset.exec = "program";
	region.dataset.programs = JSON.stringify([optionRun()?.runId, programs, programs.map(program => state.effective?.values?.[program.field])]);
	for (const program of programs) {
		const details = el("details", "program-location");
		details.dataset.f = "execution-program";
		details.dataset.program = program.platform;
		const summary = el("summary");
		summary.appendChild(el("span", "hint", program.platform + " 未识别"));
		summary.appendChild(el("span", "program-action", "指定位置"));
		details.appendChild(summary);
		const path = document.createElement("input");
		path.type = "text";
		path.dataset.f = "program-path";
		path.setAttribute("aria-label", program.platform + " 执行程序完整路径");
		path.value = state.effective?.values?.[program.field] || "";
		path.placeholder = program.command;
		const browse = el("button", "b", "浏览…");
		browse.type = "button";
		browse.dataset.f = "program-browse:" + program.platform;
		browse.onclick = async () => {
			if (browse.disabled || browse.getAttribute("aria-busy") === "true") {
				return;
			}
			const original = path.value, window = BOOT.window;
			const current = () => details.isConnected && path.isConnected && BOOT.window === window && !path.disabled && path.value === original;
			browse.disabled = true;
			browse.setAttribute("aria-busy", "true");
			try {
				const result = await api.post("/api/window/program-path", { window, platform: program.platform });
				if (current() && !result.cancelled && result.path) {
					path.value = result.path;
					path.setCustomValidity("");
				}
			} catch (error) {
				if (current()) {
					toast(error.message);
				}
			}
			finally {
				browse.removeAttribute("aria-busy");
				if (browse.isConnected) {
					browse.disabled = path.disabled;
				}
			}
		};
		const pathRow = el("div", "program-path-row");
		pathRow.appendChild(path);
		pathRow.appendChild(browse);
		const help = program.platform === "cursor" ? "需要 Cursor Agent CLI（" + program.command + "）的程序路径；Cursor.exe 是桌面编辑器，不能代替。" : "请选择原生命令「" + program.command + "」的程序完整路径。";
		const save = el("button", "b", "验证并保存");
		save.type = "button";
		save.dataset.f = "program-save:" + program.platform;
		save.onclick = async () => {
			const value = path.value.trim();
			if (!value) {
				path.setCustomValidity("请输入执行程序完整路径");
				path.reportValidity();
				return;
			}
			path.setCustomValidity("");
			save.disabled = true;
			save.setAttribute("aria-busy", "true");
			save.textContent = "正在验证并保存…";
			await editSetting(program.field, value, { runId: optionRun()?.runId, choice: execOf(work, sel) });
			save.removeAttribute("aria-busy");
			save.textContent = "验证并保存";
			if (save.isConnected) {
				const st = nodeState(sel);
				save.disabled = !!st && !st.editable;
			}
		};
		path.oninput = () => path.setCustomValidity("");
		details.appendChild(pathRow);
		details.appendChild(el("div", "hint", "未加入 PATH 的程序可能无法自动识别，可在此指定完整路径。"));
		details.appendChild(el("div", "hint", help));
		details.appendChild(el("div", "hint", optionRun() ? "程序位置按原设置来源保存，供新流程使用；当前流程保留已冻结的程序位置。" : "按原设置来源保存到用户或项目设置；未设置过时保存到项目。"));
		details.appendChild(save);
		region.appendChild(details);
	}
	const provider = parent.querySelector('[data-exec="provider"]');
	parent.insertBefore(region, provider ? provider.nextSibling : null);
}
function renderExecFields(i, meta, locked, editingName, gen, update) {
	if (gen !== inspGen || sel !== meta.id || editing !== editingName) {
		return;
	}
	const key = sigOptKey();
	const controls = el("div", "switch");
	controls.appendChild(el("span", "", "执行选项"));
	const refresh = (update && i.querySelector('[data-f="refresh-options"]')) || el("button", "iconbtn", "刷新平台/模型");
	refresh.type = "button";
	refresh.dataset.f = "refresh-options";
	const syncRefresh = () => {
		refresh.disabled = !!optInflight[sigOptKey()];
		refresh.textContent = refresh.disabled ? "正在获取…" : "刷新平台/模型";
	};
	syncRefresh();
	refresh.onclick = async () => {
		if (refresh.disabled) {
			return;
		}
		const focused = i.contains(document.activeElement) && document.activeElement.dataset.f;
		const refreshKey = sigOptKey();
		const request = optionsFor(true);
		syncRefresh();
		await request;
		if (gen !== inspGen || sel !== meta.id || editing !== editingName || sigOptKey() !== refreshKey) {
			return;
		}
		await renderInspector(true);
		const again = focused && [...i.querySelectorAll("[data-f]")].find(c => c.dataset.f === focused);
		if (again && !again.disabled) {
			again.focus();
		}
	};
	if (!update) {
		controls.appendChild(refresh);
		i.appendChild(controls);
	}
	const wrap = el("div");
	const target = update ? update.wrap : wrap;
	target.dataset.executionFields = "";
	if (!update) {
		i.appendChild(wrap);
	}
	const current = () => gen === inspGen && sel === meta.id && editing === editingName && sigOptKey() === key && target.isConnected;
	const currentLocked = () => {
		const st = nodeState(meta.id);
		return !!st && !st.editable;
	};
	const attach = () => {
		if (!current()) {
			return;
		}
		locked = currentLocked();
		renderExecutionProgramSetting(wrap);
		// Mounted fields retain their catalogue identity while another tuple loads.
		target.dataset.optionsKey = key;
		if (update) {
			const keep = element => {
				const field = element.dataset.exec;
				const mounted = [...target.children].find(c => c.dataset.exec === field);
				const replacement = [...wrap.children].find(c => c.dataset.exec === field);
				if (field === "program") {
					return !!mounted && !!replacement && mounted.dataset.programs === replacement.dataset.programs;
				}
				if (field !== "provider" && field !== "effort" && !(update.from === "effort" && field === "model")) {
					return false;
				}
				if (field === "effort") {
					return !!mounted && !!replacement && !!mounted.querySelector(".efforts") && !!replacement.querySelector(".efforts");
				}
				return !!mounted && (!replacement || !!mounted.querySelector("select") && !!replacement.querySelector("select"));
			};
			// Retained selects keep both their control and unchanged options.
			// Their contents still reflect the answer actually being attached.
			for (const field of [...wrap.children].filter(keep)) {
				const mounted = [...target.children].find(c => c.dataset.exec === field.dataset.exec);
				const previous = mounted && mounted.querySelector("select"), next = field.querySelector("select");
				if (!previous || !next) {
					continue;
				}
				const value = next.value;
				const existing = [...previous.options];
				const incoming = [...next.options];
				for (const option of incoming) {
					const retained = existing.find(o => o.value === option.value) || option;
					retained.textContent = option.textContent;
					retained.disabled = option.disabled;
					retained.title = option.title;
					previous.appendChild(retained);
				}
				for (const option of existing) {
					if (!incoming.some(o => o.value === option.value)) {
						option.remove();
					}
				}
				previous.value = value;
			}
			const previousEfforts = target.querySelector(".efforts"), nextEfforts = wrap.querySelector(".efforts");
			if (previousEfforts && nextEfforts) {
				const existing = [...previousEfforts.children], incoming = [...nextEfforts.children];
				for (const button of incoming) {
					const retained = button.matches("button[data-e]") && existing.find(b => b.dataset.e === button.dataset.e) || button;
					retained.textContent = button.textContent;
					retained.className = button.className;
					retained.disabled = button.disabled;
					previousEfforts.appendChild(retained);
				}
				for (const button of existing) {
					if (!incoming.some(b => b.matches("button[data-e]") && b.dataset.e === button.dataset.e)) {
						button.remove();
					}
				}
			}
			[...target.children].filter(element => !keep(element)).forEach(element => element.remove());
			[...wrap.children].filter(element => !keep(element)).forEach(element => target.appendChild(element));
		}
		const provider = target.querySelector('[data-exec="provider"]'), programs = target.querySelector('[data-exec="program"]');
		if (provider && programs) {
			provider.after(programs);
		}
		target.querySelectorAll("input,select,button").forEach(c => {
			c.disabled = locked || c.getAttribute("aria-busy") === "true";
		});
		return { exec: structuredClone(execOf(work, meta.id)), optKey: [key, optCache[key] ? (optCache[key].error ? "err" : "ok") : "none"] };
	};
	const commit = patch => {
		const from = patch.provider !== undefined ? "model" : patch.model !== undefined ? "effort" : "";
		if (from === "model") {
			patch.model = "";
			patch.reasoningEffort = "";
			patch.options = {};
		}
		else if (from === "effort") {
			patch.reasoningEffort = "";
			patch.options = {};
		}
		setExec(work, sel, patch);
		change();
	};
	const options = platformOptions(key);
	syncRefresh();
	if (options === undefined) {
		const displayed = platformOptions(target.dataset.optionsKey);
		const provider = execOf(work, sel).provider || displayed?.effective?.provider;
		let applied;
		// Only the same platform can supply the mounted model choices.
		if (displayed && displayed.platform === provider && target.querySelector('[data-exec="model"]')) {
			for (const option of target.querySelectorAll('[data-exec="option"]')) {
				option.remove();
			}
			const choices = target.querySelector(".efforts");
			if (choices) {
				choices.textContent = "";
				choices.appendChild(el("span", "hint", "正在获取强度档…" + optionsAccountHint));
			}
			applied = { exec: structuredClone(execOf(work, meta.id)), optKey: [key, "none"] };
		} else {
			wrap.appendChild(el("div", "lockmsg load", "正在获取平台/模型选项…" + optionsAccountHint));
			applied = attach();
		}
		const request = optionsFor();
		syncRefresh();
		request.then(() => {
			if (current()) {
				renderInspector();
			}
		});
		return applied;
	}
	wrap.textContent = "";
	if (options.unavailable) {
		const ex = execOf(work, sel);
		const pname = options.platform || ex.provider || (options.effective || {}).provider || "?";
		const lm = el("div", "lockmsg");
		if (options.host) {
			lm.appendChild(el("b", "", `宿主（主代理）「${pname}」`));
			lm.appendChild(el("div", "", "宿主负责编排与派发，本身不执行节点；请为节点选择一个执行平台。"));
		} else {
			lm.appendChild(el("b", "", `平台「${pname}」不可用`));
			lm.appendChild(el("div", "", "该平台不提供执行选择，不能作为执行平台；改选其他平台后保存生效。"));
		}
		wrap.appendChild(lm);
		const pf = el("div", "field");
		pf.dataset.exec = "provider";
		pf.appendChild(el("label", "", "平台"));
		const selP = document.createElement("select");
		selP.disabled = locked;
		selP.dataset.f = "provider";
		// The resolved value is not an execution platform, so the select holds
		// an explicit unset entry and lists only adaptered platforms.
		selP.appendChild(new Option("未选定执行平台", "", false, true));
		for (const p of options.platforms || []) {
			selP.appendChild(platformOption(p, false));
		}
		selP.onchange = () => commit({ provider: selP.value });
		pf.appendChild(selP);
		wrap.appendChild(pf);
		for (const [key, label] of [["model", "模型"], ["reasoningEffort", "推理强度"]]) {
			const f = el("div", "field");
			f.dataset.exec = key === "model" ? "model" : "effort";
			f.appendChild(el("label", "", label));
			const inp = document.createElement("input");
			inp.type = "text";
			inp.value = ex[key] || "";
			inp.disabled = locked;
			inp.dataset.f = "exec:" + key;
			inp.onchange = () => commit({ [key]: inp.value });
			f.appendChild(inp);
			wrap.appendChild(f);
		}
		return attach();
	}
	if (options.error) {
		wrap.appendChild(optionsErrorEl(options.error));
		const ex = execOf(work, sel);
		for (const [key, label] of [["provider", "平台"], ["model", "模型"], ["reasoningEffort", "推理强度"]]) {
			const f = el("div", "field");
			f.dataset.exec = key === "provider" ? "provider" : key === "model" ? "model" : "effort";
			f.appendChild(el("label", "", label));
			const inp = document.createElement("input");
			inp.type = "text";
			inp.value = ex[key] || "";
			inp.disabled = locked;
			inp.dataset.f = "exec:" + key;
			inp.onchange = () => commit({ [key]: inp.value });
			f.appendChild(inp);
			wrap.appendChild(f);
		}
		return attach();
	}
	const ex = execOf(work, sel);
	const pf = el("div", "field");
	pf.dataset.exec = "provider";
	pf.appendChild(el("label", "", "平台"));
	const selP = document.createElement("select");
	selP.disabled = locked;
	selP.dataset.f = "provider";
	const effProvider = (options.effective || {}).provider || "?";
	const effMark = executionInstalled()?.[effProvider] === false ? "·未识别" : "";
	selP.appendChild(new Option("跟随 run 默认（" + effProvider + effMark + "）", "", false, !ex.provider));
	for (const p of options.platforms || []) {
		selP.appendChild(platformOption(p, p === ex.provider));
	}
	if (ex.provider && !(options.platforms || []).includes(ex.provider)) {
		selP.appendChild(platformOption(ex.provider, true));
	}
	pf.appendChild(selP);
	wrap.appendChild(pf);
	const cat = options.catalogue || { models: [] };
	const defaultModel = options.inherited?.model || (cat["default"] || {}).model || (cat.current || {}).model || "";
	const defaultEntry = (cat.models || []).find(m => m.value === defaultModel);
	const defaultLabel = (defaultEntry && modelText(defaultEntry)) || defaultModel || "未知";
	const mf = el("div", "field");
	mf.dataset.exec = "model";
	mf.appendChild(el("label", "", "模型（按平台实时获取）"));
	const selM = document.createElement("select");
	selM.disabled = locked;
	selM.dataset.f = "model";
	selM.appendChild(new Option("跟随默认（" + defaultLabel + "）", "", false, !ex.model));
	const models = cat.models || [];
	const selectedModel = models.find(m => m.value === (ex.model || defaultModel));
	const grouped = models.some(m => m.family);
	const families = new Set();
	for (const m of models) {
		const family = m.family || m.value;
		if (grouped && families.has(family)) {
			continue;
		}
		families.add(family);
		const selected = ex.model && (m.value === ex.model || m.family && selectedModel && m.family === selectedModel.family);
		selM.appendChild(new Option(grouped ? m.familyLabel || m.label || family : modelText(m), selected ? ex.model : m.value, false, !!selected));
	}
	if (ex.model && !(cat.models || []).some(m => m.value === ex.model)) {
		selM.appendChild(new Option(ex.model + "（目录未报告）", ex.model, false, true));
	}
	mf.appendChild(selM);
	wrap.appendChild(mf);
	if (grouped && selectedModel) {
		const vf = el("div", "field");
		vf.dataset.exec = "variant";
		vf.appendChild(el("label", "", "模型规格（推理 / 速度 / 上下文）"));
		const variants = document.createElement("select");
		variants.dataset.f = "variant";
		variants.disabled = locked;
		if (!ex.model) {
			variants.appendChild(new Option("跟随默认（" + defaultLabel + "）", "", false, true));
		}
		for (const m of models.filter(m => selectedModel.family ? m.family === selectedModel.family : m.value === selectedModel.value)) {
			variants.appendChild(new Option(modelText(m), m.value, false, m.value === ex.model));
		}
		variants.onchange = () => commit({ model: variants.value });
		vf.appendChild(variants);
		wrap.appendChild(vf);
	}
	if (selectedModel && (selectedModel.contextTokens || selectedModel.outputTokens)) {
		const limits = [];
		if (selectedModel.contextTokens) {
			limits.push("上下文上限 " + selectedModel.contextTokens.toLocaleString() + " tokens");
		}
		if (selectedModel.outputTokens) {
			limits.push("输出上限 " + selectedModel.outputTokens.toLocaleString() + " tokens");
		}
		wrap.appendChild(el("div", "hint", limits.join("；") + "（原生模型上限）"));
	}
	const ef = el("div", "field");
	ef.dataset.exec = "effort";
	ef.appendChild(el("label", "", "推理强度"));
	const efforts = el("div", "efforts");
	fillEfforts(efforts, options, ex, locked);
	ef.appendChild(efforts);
	wrap.appendChild(ef);
	for (const option of [...(cat.options || []), ...((selectedModel && selectedModel.options) || [])]) {
		const field = el("div", "field");
		field.dataset.exec = "option";
		field.appendChild(el("label", "", option.label || option.id));
		const configured = (ex.options || {})[option.id];
		const inherited = options.inherited?.options?.[option.id] || option.current || "";
		const control = document.createElement(option.kind === "integer" || option.kind === "text" ? "input" : "select");
		control.dataset.f = "option:" + option.id;
		control.disabled = locked;
		if (option.kind === "integer" || option.kind === "text") {
			control.type = option.kind === "integer" ? "number" : "text";
			if (option.kind === "integer") {
				control.step = "1";
			}
			control.value = configured || "";
			control.placeholder = "跟随默认" + (inherited ? "（" + inherited + "）" : "");
		} else {
			control.appendChild(new Option("跟随默认" + (inherited ? "（" + inherited + "）" : ""), "", false, !configured));
			for (const choice of option.choices || []) {
				control.appendChild(new Option(choice.label || choice.value, choice.value, false, choice.value === configured));
			}
			if (configured && !(option.choices || []).some(c => c.value === configured)) {
				control.appendChild(new Option(configured + "（目录未报告）", configured, false, true));
			}
		}
		control.onchange = () => {
			if (!control.reportValidity()) {
				return;
			}
			const native = { ...(execOf(work, sel).options || {}) };
			if (control.value) {
				native[option.id] = control.value;
			}
			else {
				delete native[option.id];
			}
			setExec(work, sel, { options: native });
			change();
		};
		field.appendChild(control);
		wrap.appendChild(field);
	}
	selP.onchange = () => {
		commit({ provider: selP.value });
	};
	selM.onchange = () => {
		commit({ model: selM.value });
	};
	return attach();
}
// ---------- gate catalog field + editor ----------
let gateCat = null;        // last /api/gates payload
let gateErr = "";          // last /api/gates failure
async function loadGates() {
	try {
		gateCat = await api.get("/api/gates?root=" + encodeURIComponent(BOOT.root));
		gateErr = "";
	}
	catch (e) {
		gateCat = null;
		gateErr = e.message;
	}
	return gateCat;
}
const ICON = {
	edit: '<svg viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M11.5 2.5l2 2L6 12l-2.8.8L4 10z"/></svg>',
	trash: '<svg viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M2.5 4h11M6 4V2.5h4V4M4 4l.7 9.5h6.6L12 4M6.8 6.8v4.4M9.2 6.8v4.4"/></svg>',
};
function gateButton(cls, icon, text, title, onclick) {
	const b = el("button", "gbtn" + (cls ? " " + cls : ""));
	b.type = "button";
	b.title = title;
	b.innerHTML = ICON[icon];
	b.appendChild(el("span", "", text));
	b.onclick = onclick;
	return b;
}
function gateCard(g) {
	const card = el("div", "gcard");
	card.dataset.gate = g.id;
	const top = el("div", "gc-top");
	const titles = el("div", "gc-titles");
	titles.appendChild(el("div", "gc-title", g.title));
	titles.appendChild(el("code", "gc-id", g.id));
	top.appendChild(titles);
	const badges = el("div", "gc-badges");
	if (g.layer) {
		badges.appendChild(el("span", "lbadge " + g.layer, gateLayerShort(g.layer)));
	}
	const over = g.layer ? gateOverrideTag(g) : "已不存在";
	if (over) {
		badges.appendChild(el("span", "otag", over));
	}
	top.appendChild(badges);
	card.appendChild(top);
	const summary = gateSummary(g.content);
	if (summary) {
		card.appendChild(el("div", "gc-sum", summary));
	}
	if (!g.layer) {
		return card;
	}
	const acts = el("div", "gc-acts");
	acts.appendChild(gateButton("", "edit", "查看/编辑", "查看并编辑门内容", () => openGateEditor(g)));
	card.appendChild(acts);
	return card;
}
function renderGateEnabledInformation(picker) {
	if (!picker) {
		return;
	}
	const hint = picker.querySelector(".gate-disabled-info");
	if (nodeEnabled("gate")) {
		hint?.remove();
	}
	else if (!hint) {
		picker.appendChild(el("div", "hint gate-disabled-info", "质量门节点已关闭：普通门、分片门、合并门均不派发。"));
	}
}
async function renderGateField(i, locked, editingName, gen) {
	const f = el("div", "field");
	f.appendChild(el("label", "", "普通门（合并门、分片门随质量门节点开关，不并入普通列表）"));
	const list = el("div", "checks gate-picker");
	const all = el("label", "gate-summary"), allCb = document.createElement("input");
	allCb.type = "checkbox";
	allCb.disabled = true;
	allCb.dataset.f = "gates:all";
	all.appendChild(allCb);
	all.appendChild(document.createTextNode(" 全部门"));
	list.appendChild(all);
	let gates = [], loaded = true;
	try {
		const cat = await loadGates();
		if (!cat) {
			throw new Error(gateErr);
		}
		gates = (cat.gates || []).filter(g => !g.merge);
	} catch (e) {
		loaded = false;
	}
	const available = gates.map(gate => gate.id);
	if (gen !== inspGen || sel !== "gate" || editing !== editingName) {
		return;
	}
	const currentLocked = () => {
		const st = nodeState("gate");
		return !!st && !st.editable;
	};
	const sync = () => {
		const selected = gate => gatesAll(work) || work.gates.includes(gate);
		const count = available.filter(selected).length;
		allCb.checked = available.length > 0 && count === available.length;
		allCb.indeterminate = count > 0 && count < available.length;
		allCb.disabled = currentLocked() || !available.length;
		list.querySelectorAll('input[data-f^="gate:"]').forEach(cb => {
			cb.checked = selected(cb.dataset.f.slice(5));
			cb.disabled = currentLocked();
		});
	};
	const commit = edit => {
		if (!currentLocked() && available.length) {
			edit();
			change();
		}
	};
	allCb.onchange = () => commit(() => {
		work.gates = allCb.checked ? undefined : [];
	});
	const options = el("div", "gate-options");
	list.appendChild(options);
	for (const gate of gates) {
		const label = el("label", "gate-option"), cb = document.createElement("input");
		cb.type = "checkbox";
		cb.dataset.f = "gate:" + gate.id;
		cb.onchange = () => commit(() => {
			work.gates = setSel(gatesAll(work) ? available : work.gates, gate.id, cb.checked);
		});
		const text = el("span", "gate-copy");
		const heading = el("span", "gate-heading");
		heading.appendChild(el("span", "gate-name", gate.id));
		if (gate.layer) {
			heading.appendChild(el("span", "lbadge " + gate.layer, gateLayerShort(gate.layer)));
			const over = gateOverrideTag(gate);
			if (over) {
				heading.appendChild(el("span", "otag", over));
			}
		}
		text.appendChild(heading);
		if (gate.description && gate.description.trim()) {
			text.appendChild(el("span", "gate-description", gate.description));
		}
		const summary = gateSummary(gate.content);
		if (summary) {
			text.appendChild(el("span", "gc-sum", summary));
		}
		label.appendChild(cb);
		label.appendChild(text);
		const row = el("div", "gate-entry");
		row.dataset.gate = gate.id;
		row.appendChild(label);
		row.appendChild(gateButton("", "edit", "查看/编辑", "查看并编辑门内容", () => openGateEditor(gate)));
		row.appendChild(gateButton("dan", "trash", "删除", "删除这个门文件", () => deleteGate(gate)));
		options.appendChild(row);
	}
	if (loaded) {
		const add = el("button", "gnew", "＋ 新建门");
		add.type = "button";
		add.onclick = () => openGateEditor(null);
		list.appendChild(add);
		for (const gate of (gateCat.gates || []).filter(g => g.merge)) {
			const auto = el("div", "gauto");
			auto.appendChild(el("div", "gsec-h", "自动附加"));
			auto.appendChild(gateCard(gate));
			list.appendChild(auto);
		}
	}
	if (!available.length) {
		list.appendChild(el("div", "hint", loaded ? "暂无普通门；保留当前选择。" : "未能获取门列表；保留当前选择。"));
	}
	renderGateEnabledInformation(list);
	sync();
	f.appendChild(list);
	i.insertBefore(f, i.querySelector(":scope > .hint"));
}

function focusGateAction(opener, id, action = "edit") {
	if ($(".dlgwrap,.gedwrap")) {
		return;
	}
	const target = opener && opener.isConnected ? opener
		: (id && $(`#insp .gate-entry[data-gate="${id}"] .gbtn${action === "delete" ? ".dan" : ":not(.dan)"}`)) ||
		(id && $(`#insp .gcard[data-gate="${id}"] .gbtn${action === "delete" ? ".dan" : ":not(.dan)"}`)) || $("#insp .gnew") || $("#insp .iconbtn");
	target?.focus();
}

// openGateEditor shows one gate's file (g) or a new gate (g null) in a modal
// split editor. Gate files are not configuration drafts: saving writes the
// file and never marks the configuration dirty.
function openGateEditor(g) {
	const opener = document.activeElement;
	let gate = g, orig = g ? g.content : "", chosen = ["project"], busy = false;
	const wrap = el("div", "gedwrap");
	wrap.tabIndex = -1;
	const box = el("div", "ged");
	box.setAttribute("role", "dialog");
	box.setAttribute("aria-modal", "true");
	box.setAttribute("aria-labelledby", "gate-editor-title");
	box.dataset.tab = "edit";
	box.tabIndex = -1;
	const hd = el("div", "ged-hd");
	const main = el("div", "main");
	const closeB = el("button", "iconbtn ged-x", "✕");
	closeB.type = "button";
	closeB.title = "关闭（Esc）";
	hd.appendChild(main);
	hd.appendChild(closeB);
	const tabs = el("div", "ged-tabs");
	for (const [key, text] of [["edit", "编辑"], ["preview", "预览"]]) {
		const t = el("button", "", text);
		t.type = "button";
		t.dataset.tab = key;
		t.setAttribute("aria-pressed", String(key === "edit"));
		t.onclick = () => {
			box.dataset.tab = key;
			tabs.querySelectorAll("button").forEach(b => b.setAttribute("aria-pressed", String(b.dataset.tab === key)));
		};
		tabs.appendChild(t);
	}
	const body = el("div", "ged-body");
	const src = document.createElement("textarea");
	src.className = "ged-src";
	src.spellcheck = false;
	src.value = orig;
	src.setAttribute("aria-label", "门内容（Markdown）");
	const prev = el("div", "ged-prev md");
	prev.setAttribute("aria-label", "预览");
	body.appendChild(src);
	body.appendChild(prev);
	const err = el("div", "ged-err");
	err.setAttribute("role", "alert");
	const ft = el("div", "ged-ft");
	const counts = el("span", "counts"), unsaved = el("span", "unsaved", "未保存"), saved = el("span", "savedtick");
	const hint = el("span", "fhint", "保存后从下一个尚未开始的门节点生效；已开始节点的重试、中断恢复仍用原内容。");
	const cancelB = el("button", "b", "取消");
	cancelB.type = "button";
	const saveB = el("button", "b pri", "保存");
	saveB.type = "button";
	saveB.title = "保存（Ctrl/⌘+S）";
	for (const n of [counts, unsaved, saved, hint, el("span", "sp"), cancelB, saveB]) {
		ft.appendChild(n);
	}
	box.appendChild(hd);
	box.appendChild(tabs);
	box.appendChild(body);
	box.appendChild(err);
	box.appendChild(ft);
	wrap.appendChild(box);

	let idInp = null, idMsg = null;
	const changed = () => src.value !== orig || (!gate && idInp.value.trim() !== "");
	function renderHead() {
		main.textContent = "";
		const h = el("h2");
		h.id = "gate-editor-title";
		main.appendChild(h);
		if (!gate) {
			h.appendChild(el("span", "", "新建门"));
			const row = el("div", "ged-new");
			const idBox = el("div", "ged-id");
			idInp = document.createElement("input");
			idInp.type = "text";
			idInp.placeholder = "门 ID，如 security-review";
			idInp.spellcheck = false;
			idInp.setAttribute("aria-label", "门 ID");
			idMsg = el("div", "ged-msg");
			idMsg.setAttribute("aria-live", "polite");
			idInp.oninput = update;
			idBox.appendChild(idInp);
			idBox.appendChild(idMsg);
			const chips = el("div", "chips");
			chips.setAttribute("role", "group");
			chips.setAttribute("aria-label", "写入层");
			for (const layer of ["user", "project"]) {
				const c = el("button", "lchip", gateLayerName(layer));
				c.type = "button";
				c.title = gateCat.dirs[layer];
				c.setAttribute("aria-pressed", String(chosen.includes(layer)));
				c.onclick = () => {
					chosen = setSel(chosen, layer, !chosen.includes(layer));
					c.setAttribute("aria-pressed", String(chosen.includes(layer)));
					update();
				};
				chips.appendChild(c);
			}
			row.appendChild(idBox);
			row.appendChild(chips);
			main.appendChild(row);
			return;
		}
		h.appendChild(el("span", "", gate.title));
		h.appendChild(el("span", "lbadge " + gate.layer, gateLayerShort(gate.layer)));
		const over = gateOverrideTag(gate);
		if (over) {
			h.appendChild(el("span", "otag", over));
		}
		if (gate.merge) {
			h.appendChild(el("span", "otag", "自动附加 · 不可删除"));
		}
		const path = el("button", "ged-path", gate.path);
		path.type = "button";
		path.title = "点击复制文件路径";
		path.onclick = async () => {
			try {
				await navigator.clipboard.writeText(gate.path);
				path.dataset.copied = "1";
				setTimeout(() => {
					delete path.dataset.copied;
				}, 1200);
			}
			catch (e) {
				getSelection().selectAllChildren(path);
			}
		};
		main.appendChild(path);
	}
	function update() {
		box.setAttribute("aria-busy", String(busy));
		src.readOnly = busy;
		box.querySelectorAll("input,button").forEach(c => {
			c.disabled = busy;
		});
		prev.innerHTML = renderMarkdown(src.value);
		const text = src.value;
		counts.textContent = `${text.length} 字符 · ${text ? text.split("\n").length : 0} 行`;
		unsaved.classList.toggle("show", changed());
		const id = gate ? gate.id : idInp.value.trim();
		if (!gate) {
			const layerHint = gateLayerHint(id, chosen, gateCat);
			idMsg.textContent = layerHint || (chosen.length ? "小写字母、数字与连字符" : "至少选择一个层");
			idMsg.classList.toggle("warn", !!layerHint);
		}
		saveB.disabled = busy || !text.trim() || (gate ? text === orig : !id || !chosen.length);
	}
	async function doSave() {
		if (saveB.disabled) {
			return;
		}
		const content = src.value;
		const id = gate ? gate.id : idInp.value.trim();
		const creating = !gate;
		const layers = chosen.slice();
		const savedLayer = gate ? gate.layer : GATE_LAYERS.filter(layer => layers.includes(layer)).pop();
		const focused = box.contains(document.activeElement) ? document.activeElement : null;
		busy = true;
		if (focused && !$(".dlgwrap")) {
			(src.getClientRects().length ? src : box).focus();
		}
		update();
		err.classList.remove("show");
		saved.textContent = "";
		try {
			const result = gate
				? await api.post("/api/gates", { root: BOOT.root, operation: "save", id, layer: gate.layer, path: gate.path, content, revision: gate.revision })
				: await api.post("/api/gates", { root: BOOT.root, operation: "create", id, layers, content });
			const catalog = await loadGates();
			if (!catalog) {
				throw new Error("写入已完成，但门目录刷新失败：" + gateErr + "。编辑内容已保留，请关闭后重新查看。");
			}
			const effective = catalog.gates.find(x => x.id === id);
			if (!effective) {
				throw new Error("门文件已保存，但目录中已不存在；请重新查看。");
			}
			if (effective.layer !== savedLayer) {
				if (!creating) {
					throw new Error("写入已完成，但生效层已在别处改变。编辑内容已保留，请复制内容并关闭后重新查看；不会改写其他层。");
				}
				gateEditor = null;
				wrap.remove();
				toast(`已保存到${(creating ? layers : [savedLayer]).map(gateLayerName).join("、")}；当前生效的仍是${gateLayerName(effective.layer)}同名门。`);
				await renderInspector(true);
				focusGateAction(null, null);
				return;
			}
			gate = { ...effective, path: result.path, content, revision: result.revision };
			orig = content;
			renderHead();
			saved.textContent = "✓ 已保存";
			setTimeout(() => {
				saved.textContent = "";
			}, 2000);
			await renderInspector(true);
		} catch (e) {
			err.textContent = "保存失败：" + e.message;
			err.classList.add("show");
			await renderInspector(true);
		}
		busy = false;
		update();
		if (focused && wrap.isConnected && gateEditor?.close === close && !$(".dlgwrap") &&
			(document.activeElement === document.body || document.activeElement === src || document.activeElement === box || document.activeElement === wrap)) {
			const target = focused.isConnected && !focused.disabled && focused.getClientRects().length ? focused : src.getClientRects().length ? src : closeB;
			target.focus();
		}
	}
	async function close() {
		if (busy) {
			return false;
		}
		if (changed()) {
			const r = await dlg({ title: "放弃未保存的修改？", msg: "门内容有未保存的修改，关闭后将丢失。", ok: "放弃修改", cancel: "继续编辑", danger: true });
			if (r !== true) {
				if (wrap.isConnected && gateEditor?.close === close && !$(".dlgwrap")) {
					(src.getClientRects().length ? src : closeB).focus();
				}
				return false;
			}
		}
		gateEditor = null;
		wrap.classList.add("out");
		setTimeout(() => {
			wrap.remove();
			focusGateAction(opener, g?.id);
		}, 160);
		return true;
	}
	src.oninput = update;
	src.addEventListener("keydown", e => {
		if (src.readOnly || e.key !== "Tab" || e.shiftKey || e.ctrlKey || e.metaKey || e.altKey) {
			return;
		}
		e.preventDefault();
		src.setRangeText("  ", src.selectionStart, src.selectionEnd, "end");
		update();
	});
	wrap.addEventListener("keydown", e => {
		trapModalTab(e, wrap);
		if (e.key === "Escape") {
			e.preventDefault();
			close();
		}
		else if ((e.ctrlKey || e.metaKey) && e.key.toLowerCase() === "s") {
			e.preventDefault();
			doSave();
		}
	});
	wrap.addEventListener("mousedown", e => {
		if (e.target === wrap) {
			close();
		}
	});
	closeB.onclick = close;
	cancelB.onclick = close;
	saveB.onclick = doSave;
	renderHead();
	update();
	document.body.appendChild(wrap);
	gateEditor = { changed, close };
	setTimeout(() => (idInp || src).focus());
}

// deleteGate confirms with the outcome the server applies: fallback to a lower
// layer, or removal from every explicit configuration list.
async function deleteGate(g) {
	const opener = document.activeElement;
	const expected = baselineRev || state.revisions;
	await loadGates();
	const current = gateCat && gateCat.gates.find(gate => gate.id === g.id);
	if (!current || current.layer !== g.layer || current.path !== g.path || current.revision !== g.revision) {
		toast("门已在别处被修改，请重新查看后再删除。");
		await renderInspector(true);
		focusGateAction(opener, g.id, "delete");
		return;
	}
	g = current;
	const lower = g.layers.slice(0, -1);
	const affected = lower.length ? [] : (g.references || []);
	let msg = `将删除${gateLayerName(g.layer)}文件：\n${g.path}\n\n`;
	if (lower.length) {
		msg += `删除后回退到${gateLayerName(lower[lower.length - 1])}的同名门，各配置对它的选择保持不变。`;
	}
	else if (affected.length) {
		msg += "其他层没有同名门，删除后它将不复存在，并从以下配置的显式门列表中移除（含同名遮蔽项）：\n" + affected.map(o => `· ${o.name}（${gateLayerName(o.scope)}）`).join("\n");
	}
	else {
		msg += "其他层没有同名门，删除后它将不复存在；没有配置显式选择它。";
	}
	if (await dlg({ title: `删除门「${g.title}」？`, msg, ok: "删除", danger: true }) !== true) {
		if (!opener?.isConnected) {
			await renderInspector(true);
		}
		focusGateAction(opener, g.id, "delete");
		return;
	}
	try {
		const r = await api.post("/api/gates", { root: BOOT.root, operation: "delete", id: g.id, layer: g.layer, path: g.path, layers: g.layers, revision: g.revision, expected });
		const fallback = r.deletion && r.deletion.fallback;
		if (!fallback && dirty && !gatesAll(work)) {
			work.gates = work.gates.filter(id => id !== g.id);
		}
		// Dirty content can adopt only the commit checked against its own baseline.
		if (dirty && baselineRev === expected && r.deletion?.revisions) {
			baselineRev = r.deletion.revisions;
		}
		if (r.deletion && (r.deletion.cleaned || []).length) {
			if (dirty) {
				await loadState();
				const changed = layersChanged(state);
				if (changed.length) {
					await onRevisionsChanged(changed);
				}
				else {
					render();
				}
			}
			else {
				await reloadLibrary(editing);
			}
		}
		toast(fallback ? `已删除，现由${gateLayerName(fallback)}的同名门生效` : `已删除门「${g.title}」`);
	} catch (e) {
		toast("删除失败：" + e.message);
	}
	await renderInspector(true);
	focusGateAction(opener, g.id, "delete");
}
function snapshot() {
	const o = {};
	for (const n of RESP) {
		o[n.id] = nodeSig(n.id);
	}
	return o;
}
function change() {
	const match = BOOT.mode === "library" && !selectedRun() ? matchingConfiguration() : (state.configurations || []).find(o => o.name === editing && configurationSignature(o.configuration, o.enabledNodes) === configurationSignature(work));
	dirty = !match;
	if (match) {
		editing = match.name;
		editingScope = match.scope || "project";
	}
	render();
}

// ---------- drawer ----------
// The library overlays the canvas from the left, so opening it fits the graph
// again over the narrower band; fitContent also clears viewAdjusted.
function openDrawer() {
	$("#drawer").classList.add("open");
	$("#scrim").classList.add("show");
	fitContent(0);
}
// Closing the library has two branches. Without a user-adjusted view the canvas
// is refitted over the freed width. With one, the view is kept: applyView only
// clamps it to the widened band, so the content moves by at most the freed
// drawer width and never returns to the fit position. The inspector's ✕ and a
// blank-canvas click close that panel without calling either — the band only
// gains width there, so the view stays exactly where the user left it.
function closeDrawer() {
	$("#drawer").classList.remove("open");
	$("#scrim").classList.remove("show");
	saveMode = false;
	pendingDo = null;
	renderSaveBar();
	if (!viewAdjusted) {
		fitContent(0);
	}
	else {
		applyView();
	}
}
{
$("#scrim").onclick = () => closeDrawer();
$("#libBtn").onclick = () => {
	$("#drawer").classList.contains("open") ? closeDrawer() : openDrawer();
};
}

function isBuiltin(o) {
	return !!o && (!!o.builtin || o.source === "default");
}
function scopeLabel(o) {
	return o.source === "default" ? "内置" : o.scope === "user" ? "用户层" : o.scope === "project" ? "项目层" : "未知层";
}

// In save mode a list click is a save target per §3.4.2; otherwise it picks
// the configuration to edit (through the dirty guard).
async function listClick(o) {
	if (saveMode) {
		saveTarget(o);
		return;
	}
	await guardDirtyThen(() => pickConfiguration(o.name));
}
async function saveTarget(o) {
	const scope = o.source === "default" ? $("#saveBar").querySelector('[aria-label="新配置保存位置"]')?.value || "project" : o.scope || "project";
	if (o.name === editing && option(editing)) {
		await doSave(scope, o.name, true);
		return;
	}
	const ok = await dlg({ title: "覆盖确认", msg: `用当前草稿覆盖「${o.name}」（${scopeLabel(o)}）？`, ok: "覆盖", danger: true });
	if (ok) {
		await doSave(scope, o.name, true);
	}
}
function renderDrawer() {
	const list = $("#cfgList");
	list.textContent = "";
	for (const o of state.configurations || []) {
		const item = el("div", "cfg" + (o.name === editing ? " on" : ""));
		const n = el("div", "n");
		n.appendChild(el("span", "", o.name));
		if (o.name === currentName()) {
			n.appendChild(el("span", "curmark", "（当前）"));
		}
		if (isBuiltin(o)) {
			n.appendChild(el("span", "badge end", "内置"));
		}
		else {
			n.appendChild(el("span", "badge end", o.scope === "user" ? "用户" : "项目"));
		}
		const bound = boundRuns(o.name);
		// Up to two bound runs name themselves inline; more collapse to a count
		// that expands into a scrollable list inside the card.
		if (bound.length && bound.length <= 2) {
			const badge = el("span", "badge run", `绑定 ${bound.map(runRef).join("、")}`);
			badge.title = bound.join("、");
			n.appendChild(badge);
		}
		item.appendChild(n);
		const m = el("div", "m");
		const qs = (o.configuration.qaModes || []).join("+") || "无 QA";
		m.textContent = `${scopeLabel(o)} · ${qs}`;
		item.appendChild(m);
		if (bound.length > 2) {
			const det = el("details", "boundruns");
			det.open = !!boundOpen[o.name];
			const sum = el("summary", "badge run", `绑定 ${bound.length} 个 run`);
			sum.title = bound.join("、");
			det.appendChild(sum);
			for (const id of bound) {
				const line = el("div", "", runRef(id));
				line.title = id;
				det.appendChild(line);
			}
			det.onclick = ev => ev.stopPropagation();
			det.addEventListener("toggle", () => {
				boundOpen[o.name] = det.open;
			});
			item.appendChild(det);
		}
		const acts = el("div", "acts");
		const builtin = isBuiltin(o);
		const canRD = !builtin && !bound.length;
		if (canRD) {
			const rn = el("button", "", "重命名");
			rn.onclick = async ev => {
				ev.stopPropagation();
				const name = await dlg({ title: "重命名配置", input: o.name, ok: "重命名" });
				if (!name || name === o.name) {
					return;
				}
				await guardDirtyThen(async () => {
					try {
						await api.post("/api/configurations", { root: BOOT.root, operation: "rename", scope: o.scope || "project", name: o.name, newName: name, expected: baselineRev || state.revisions });
						if (editing === o.name) {
							editing = name;
						} // identity update; draft preserved
						await reloadLibrary(name);
					} catch (e) {
						toast(e.message);
					}
				});
			};
			acts.appendChild(rn);
		}
		const cp = el("button", "", "复制");
		cp.onclick = async ev => {
			ev.stopPropagation();
			await guardDirtyThen(async () => {
				try {
					const r = await api.post("/api/configurations", { root: BOOT.root, operation: "copy", scope: o.scope || "project", source: o.name, expected: baselineRev || state.revisions });
					await reloadLibrary(r.name || editing);
				}
				catch (e) {
					toast(e.message);
				}
			});
		};
		acts.appendChild(cp);
		if (canRD) {
			const del = el("button", "del", "删除");
			del.onclick = async ev => {
				ev.stopPropagation();
				const ok = await dlg({ title: "删除配置", msg: `删除「${o.name}」？此操作不可撤销。`, ok: "删除", danger: true });
				if (!ok) {
					return;
				}
				await guardDirtyThen(async () => {
					try {
						await api.post("/api/configurations", { root: BOOT.root, operation: "delete", scope: o.scope || "project", name: o.name, expected: baselineRev || state.revisions });
						await reloadLibrary(editing);
					}
					catch (e) {
						toast(e.message);
					}
				});
			};
			acts.appendChild(del);
		}
		if (!o.active) {
			const use = el("button", "", "设为默认");
			use.onclick = async ev => {
				ev.stopPropagation();
				await guardDirtyThen(async () => {
					try {
						await api.post("/api/configurations", { root: BOOT.root, operation: "use", name: o.name, expected: baselineRev || state.revisions });
						await reloadLibrary(editing);
					}
					catch (e) {
						toast(e.message);
					}
				});
			};
			acts.appendChild(use);
		}
		item.appendChild(acts);
		item.onclick = () => listClick(o);
		list.appendChild(item);
	}
	const ft = $("#drawerFt");
	if (state.error) {
		ft.textContent = "⚠ " + state.error;
	}
	else {
		ft.textContent = `${(state.configurations || []).length} 项配置`;
	}
	renderSaveBar();
	renderSettingsRow();
}
async function pickConfiguration(name) {
	if (name === editing) {
		return;
	}
	const o = option(name);
	editing = name;
	editingScope = o ? (o.scope || "project") : "project";
	setDraft(o);
	dirty = false;
	sel = null;
	selKey = null;
	render();
	fitContent(0);
}
$("#newCfg").onclick = async () => {
	await guardDirtyThen(async () => {
		for (;;) {
			const name = await dlg({ title: "新建配置", input: uniqueName("新配置"), ok: "创建" });
			if (!name) {
				return;
			}
			if (option(name)) {
				toast(`「${name}」已存在，请换一个名字`);
				continue;
			}
			editing = name;
			editingScope = "project";
			setDraft();
			dirty = true;
			sel = null;
			selKey = null;
			render();
			return;
		}
	});
};
function uniqueName(base) {
	const names = new Set((state.configurations || []).map(o => o.name));
	if (!names.has(base)) {
		return base;
	}
	for (let i = 2;; i++) {
		if (!names.has(base + " " + i)) {
			return base + " " + i;
		}
	}
}

// ---------- panel selection preference ----------
async function editSetting(name, value, selection) {
	// The write is expected against the draft baseline, not a fresh re-read:
	// an intervening external edit must surface as a conflict instead of being
	// silently absorbed into the baseline.
	const expected = baselineRev || state.revisions;
	try {
		const r = await api.post("/api/settings", { root: BOOT.root, name, value: String(value), expected, ...selection });
		await loadState();
		baselineRev = r.revisions || state.revisions;
		render();
	} catch (e) {
		toast(e.message);
		render();
	}
}
function renderSettingsRow() {
	const row = $("#setrow");
	row.textContent = "";
	const v = (state.effective && state.effective.values) || {};
	const selLab = el("label");
	const cb = document.createElement("input");
	cb.type = "checkbox";
	cb.checked = !!v.panelSelection;
	cb.onchange = () => editSetting("panelSelection", cb.checked ? "true" : "false");
	selLab.appendChild(cb);
	selLab.appendChild(document.createTextNode(" 受理时用面板选择（关闭则走对话）"));
	row.appendChild(selLab);
}

// ---------- save mode ----------
function renderSaveBar() {
	const bar = $("#saveBar");
	if (saveMode && $("#drawer").classList.contains("open") && bar.contains(document.activeElement)) {
		return;
	}
	const nameDraft = bar.querySelector("input[type=text]")?.value;
	const scopeDraft = bar.querySelector('[aria-label="新配置保存位置"]')?.value;
	const targetDraft = bar.querySelector('[aria-label="保存到已有配置"]')?.value;
	bar.textContent = "";
	if (!saveMode || !$("#drawer").classList.contains("open")) {
		return;
	}
	const box = el("div", "savebar");
	const bound = boundRuns(editing);
	box.appendChild(el("div", "", "存为新配置，或选择已有配置保存："));
	const row1 = el("div", "row");
	const nameInp = document.createElement("input");
	nameInp.type = "text";
	nameInp.value = nameDraft ?? uniqueName(editing + " 副本");
	nameInp.setAttribute("aria-label", "新配置名称");
	const scopeSel = document.createElement("select");
	scopeSel.style.width = "90px";
	scopeSel.setAttribute("aria-label", "新配置保存位置");
	scopeSel.appendChild(new Option("项目", "project"));
	scopeSel.appendChild(new Option("用户", "user"));
	if (scopeDraft) {
		scopeSel.value = scopeDraft;
	}
	const create = el("button", "sm", "存为新配置");
	create.onclick = () => {
		const nm = nameInp.value.trim();
		if (nm) {
			doSave(scopeSel.value, nm, false);
		}
	};
	row1.appendChild(nameInp);
	row1.appendChild(scopeSel);
	row1.appendChild(create);
	box.appendChild(row1);
	const row2 = el("div", "row save-existing");
	const targetSel = document.createElement("select");
	targetSel.setAttribute("aria-label", "保存到已有配置");
	targetSel.appendChild(new Option("选择已有配置…", ""));
	for (const o of state.configurations || []) {
		targetSel.appendChild(new Option(`${o.name}（${scopeLabel(o)}）`, JSON.stringify([o.scope || "project", o.name])));
	}
	if (targetDraft) {
		if (![...targetSel.options].some(o => o.value === targetDraft)) {
			const missing = new Option("目标已不可用，请重新选择", targetDraft);
			missing.disabled = true;
			targetSel.appendChild(missing);
		}
		targetSel.value = targetDraft;
	}
	const overwrite = el("button", "sm", "保存");
	const updateTarget = () => {
		overwrite.disabled = !targetSel.value || targetSel.selectedOptions[0].disabled;
	};
	targetSel.onchange = updateTarget;
	updateTarget();
	overwrite.onclick = () => {
		const target = (state.configurations || []).find(o => JSON.stringify([o.scope || "project", o.name]) === targetSel.value);
		if (target) {
			saveTarget(target);
		}
		else {
			toast("目标已不可用，请重新选择");
			renderSaveBar();
		}
	};
	row2.appendChild(targetSel);
	row2.appendChild(overwrite);
	box.appendChild(row2);
	box.appendChild(el("div", "hint", "尚未覆盖的内置配置使用上方保存位置；已有配置保持原位置。"));
	const hint = el("div", "hint");
	const boundNote = bound.length <= 2 ? `（${bound.map(runRef).join("、")}）` : "";
	hint.textContent = bound.length ? `「${editing}」被 ${bound.length} 个未结束 run 绑定${boundNote}；保存它影响其后续派发。` : "保存到其他配置不影响任何已绑定 run。";
	hint.title = bound.join("、");
	box.appendChild(hint);
	const cancel = el("button", "sm", "取消");
	cancel.onclick = () => {
		saveMode = false;
		pendingDo = null;
		renderSaveBar();
	};
	box.appendChild(cancel);
	bar.appendChild(box);
}
async function doSave(scope, name, overwrite) {
	try {
		await save(scope, name, overwrite);
		openDrawer();
	} catch (e) {
		toast(e.message);
	}
}
function openSaveMode() {
	saveMode = true;
	openDrawer();
	renderSaveBar();
	renderDrawer();
}
// The bar keeps a focused field; content that arrived meanwhile shows once the
// focus leaves it.
$("#saveBar").addEventListener("focusout", event => {
	if (!event.currentTarget.contains(event.relatedTarget)) {
		setTimeout(renderSaveBar);
	}
});
$("#save").onclick = async () => {
	await finishNodeEdits();
	if (!dirty && option(editing) && !isBuiltin(option(editing))) {
		toast("没有未保存的修改");
		return;
	}
	openSaveMode();
};

// ---------- footer / select / window lifecycle ----------
function renderRunSelector() {
	const s = $("#runSel");
	const runs = (state && state.runs) || [];
	const reasons = $("#runErrors");
	reasons.textContent = "";
	if (BOOT.mode === "intake" || !runs.length) {
		s.style.display = "none";
		return;
	}
	for (const r of runs.filter(r => r.error)) {
		const reason = el("div", "", `${runLabel(r)}：${r.error}`);
		reason.title = reason.textContent;
		reasons.appendChild(reason);
	}
	s.style.display = "";
	const cur = s.value;
	s.textContent = "";
	s.appendChild(new Option("配置库（不选 run）", "", false, runID === ""));
	for (const r of runs) {
		const opt = new Option(runLabel(r), r.runId, false, r.runId === (runID || (selectedRun() || {}).runId));
		opt.title = r.error ? `${r.runId}：${r.error}` : r.runId;
		opt.disabled = !!r.error;
		s.appendChild(opt);
	}
	const eff = s.value;
	if (runID === null) {
		runID = eff;
	}
	s.value = runID === null ? eff : runID;
	s.onchange = async () => {
		const v = s.value;
		await guardDirtyThen(async () => {
			try {
				await api.post("/api/window/run", { window: BOOT.window, runId: v });
			}
			catch (e) {
				toast(e.message);
				return;
			}
			runID = v;
			const run = selectedRun();
			const o = run && run.configuration && option(run.configuration);
			if (o) {
				editing = o.name;
				editingScope = o.scope || "project";
				setDraft(o);
				dirty = false;
			}
			sel = null;
			selKey = null;
			render();
			fitContent(0);
		});
		// Re-render the selector so a cancelled guard snaps the value back.
		renderRunSelector();
	};
}
function renderHeader() {
	$("#cfgTitle").textContent = editing || "—";
	const run = selectedRun();
	$("#curBadge").style.display = editing === currentName() ? "" : "none";
	$("#dirtyBadge").style.display = dirty ? "" : "none";
	const ri = $("#runinfo");
	ri.textContent = "";
	if (run) {
		ri.appendChild(el("span", "dot"));
		const running = (run.nodes || []).filter(n => n.running).map(n => LABEL[n.node] || n.node).join("、");
		const info = el("span", "", `${runLabel(run)} · 绑定「${run.configuration}」` + (running ? " · 正在跑：" + running : ""));
		info.title = run.runId;
		ri.appendChild(info);
	} else if (selectedRunTerminal()) {
		ri.appendChild(el("span", "dot idle"));
		const info = el("span", "", runRef(runID));
		info.title = runID;
		ri.appendChild(info);
	} else {
		ri.appendChild(el("span", "dot idle"));
		ri.appendChild(el("span", "", BOOT.mode === "intake" ? "受理阶段/新建run" : "配置库管理"));
	}
}
function render() {
	if (!state) {
		return;
	}
	renderHeader();
	renderRunSelector();
	renderNodes(lastSigs);
	renderInspector();
	renderDrawer();
	renderFooter();
	syncRequirementContext();
	lastSigs = snapshot();
	drawn = JSON.stringify([state, winInfo]);
}
let lastSigs = null;

// ---------- requirement reader ----------
function currentRequirementContext() {
	const run = selectedRun();
	return run ? "run:" + run.runId : (BOOT.intakePath ? "intake:" + BOOT.intakePath : "library");
}
function syncRequirementContext() {
	const context = currentRequirementContext();
	if (context === requirementContext) {
		return;
	}
	requirementContext = context;
	requirementSeq++;
	$("#requirementSource").textContent = "";
	$("#requirementVersion").textContent = "";
	$("#requirementContent").textContent = "";
	$("#requirementContent").scrollTop = 0;
	$("#requirementStatus").textContent = "";
	if (!$("#requirementPanel").hidden) {
		void loadRequirement();
	}
}
async function loadRequirement() {
	if (gone || !$("#requirementPanel") || $("#requirementPanel").hidden) {
		return;
	}
	const context = currentRequirementContext(), seq = ++requirementSeq;
	if (context === "library") {
		$("#requirementStatus").textContent = "当前为配置库视图。选择一个流程，即可阅读它绑定的需求全文。";
		return;
	}
	const status = $("#requirementStatus"), content = $("#requirementContent");
	if (!content.textContent) {
		status.textContent = "正在读取需求全文…";
	}
	try {
		const run = selectedRun();
		const doc = await api.get("/api/requirement?window=" + encodeURIComponent(BOOT.window) + (run ? "&runId=" + encodeURIComponent(run.runId) : ""));
		if (gone || seq !== requirementSeq || context !== currentRequirementContext() || !$("#requirementPanel") || $("#requirementPanel").hidden) {
			return;
		}
		$("#requirementSource").textContent = doc.source || "";
		$("#requirementSource").title = doc.source || "";
		$("#requirementVersion").textContent = doc.revision ? "版本 " + doc.revision.slice(0, 12) : "";
		$("#requirementVersion").title = doc.revision || "";
		status.classList.toggle("pending", !!doc.source && (doc.intake || doc.revision !== doc.boundRevision));
		status.textContent = !doc.source ? "当前上下文尚未绑定需求文件。" : doc.revision !== doc.boundRevision ? "文件已更新 · 此版本尚未确认" : doc.intake ? "受理材料 · 尚未选择" : "与当前已确认的需求版本一致";
		if (content.textContent !== doc.content) {
			const top = content.scrollTop;
			content.textContent = doc.content;
			content.scrollTop = top;
		}
	} catch (error) {
		if (gone || seq !== requirementSeq || context !== currentRequirementContext() || !$("#requirementPanel") || $("#requirementPanel").hidden) {
			return;
		}
		status.classList.add("pending");
		status.textContent = "读取失败，将自动重试：" + error.message;
		content.textContent = "";
		$("#requirementVersion").textContent = "";
	}
}
function closeRequirement() {
	$("#requirementPanel").hidden = true;
	requirementSeq++;
	$("#requirementBtn").setAttribute("aria-expanded", "false");
	$("#requirementBtn").focus();
}
{
	$("#requirementBtn").onclick = () => {
		if (!$("#requirementPanel").hidden) {
			closeRequirement();
			return;
		}
		if (!$("#reviewPanel").hidden) {
			closeReview();
		}
		$("#requirementPanel").hidden = false;
		$("#requirementBtn").setAttribute("aria-expanded", "true");
		syncRequirementContext();
		void loadRequirement();
		$("#requirementClose").focus();
	};
	$("#requirementClose").onclick = closeRequirement;
}

// ---------- original pre-development review reports ----------
let reviewDocument = null, reviewContext = "", reviewSignature = "", reviewRequest = 0;
const reviewSeen = new Set();
const dispositionLabel = choice => ({ CONFIRM:"已采纳", DISMISS:"不采纳", DEFER:"不采纳", RESEVERITIZE:"用户调整等级", INVALIDATE_FINDING:"用户判定无效" }[choice] || choice);
function closeReview() {
	$("#reviewPanel").hidden = true;
	$("#reviewBtn").setAttribute("aria-expanded", "false");
	$("#reviewBtn").focus();
}
// A report that arrives on its own leaves focus where the user is working,
// unless the requirement panel it replaces held that focus.
function openReview(takeFocus = true) {
	takeFocus ||= $("#requirementPanel").contains(document.activeElement);
	$("#requirementPanel").hidden = true;
	$("#requirementBtn").setAttribute("aria-expanded", "false");
	$("#reviewPanel").hidden = false;
	$("#reviewBtn").setAttribute("aria-expanded", "true");
	if (takeFocus) {
		$("#reviewClose").focus();
	}
}
function reviewText(parent, label, text, className = "review-field") {
	if (!text) {
		return;
	}
	const value = el("div", className);
	if (label) {
		value.appendChild(el("b", "", label));
	}
	value.appendChild(document.createTextNode(text));
	parent.appendChild(value);
}
function appendOriginalFinding(parent, finding) {
	const labels = {severityRationale:"原定级理由", category:"原分类", requirement:"需求依据", normalPath:"正常复现路径", actualError:"实际问题", deferralImpact:"延期影响"};
	for (const [key, label] of Object.entries(labels)) {
		reviewText(parent, label, finding[key]);
	}
	if ((finding.locations || []).length) {
		reviewText(parent, "证据位置", finding.locations.join("\n"));
	}
	const verification = finding.verification || {};
	if (Object.values(verification).some(Boolean)) {
		const details = el("details", "review-details");
		details.appendChild(el("summary", "", "查看审查者逐项核验"));
		for (const [key, label] of Object.entries({ scope: "范围", severity: "严重度", causality: "因果", reproduction: "复现", classification: "分类" })) {
			reviewText(details, label, verification[key]);
		}
		parent.appendChild(details);
	}
}
function renderReviews() {
	const content = $("#reviewContent");
	content.textContent = "";
	const requirementAsk = reviewDocument?.pendingRequirementAsk;
	if (requirementAsk) {
		const notice = el("section", "review-finding");
		notice.id = "pendingRequirement";
		notice.appendChild(el("h3", "", "请求已接纳 · 需确认需求和方案变更"));
		reviewText(notice,"",requirementAsk.package?.intake ? "本次完整候选材料及版本已保存可查，采用与否尚待决定。请回到对话了解当前问题、具体改法及变更影响，再确认采用或保留原确认。关闭此侧栏会保留当前等待。" : "需求变更确认尚未完成，相关流程和意见处置正在等待。请回到对话说明当前问题和具体改法；完整需求和方案仍写入同一正式文件，预检留档后按原入口确认。关闭此侧栏会保留当前等待。");
		content.appendChild(notice);
	}
	let pending = 0;
	for (const action of reviewDocument?.review?.actions || []) {
		const title = LABEL[action.action] || action.action;
		(action.candidates || []).forEach((candidate, index) => {
			const report = el("details", "review-report");
			report.open = index === action.candidates.length - 1;
			report.appendChild(el("summary", "", `${title} · 第 ${index+1} 份报告 · 原结论 ${candidate.rawStatus}${candidate.excluded ? " · 已排除，原文保留" : ""}`));
			const body = el("div", "review-report-body");
			const source = el("details", "review-details");
			source.appendChild(el("summary", "", "版本与来源"));
			reviewText(source, "需求版本", candidate.requirementRevision, "review-meta");
			reviewText(source, "报告标识", candidate.resultDigest, "review-meta");
			body.appendChild(source);
			reviewText(body, "原审查结论", candidate.message || "（审查者未附结论正文）", "review-original");
			if (!(candidate.findings || []).length) {
				reviewText(body, "", "本报告无审查意见。原报告保留可查，程序按配置继续。", "review-meta");
			}
			for (const finding of candidate.findings || []) {
				const item = el("section", "review-finding"), original = finding.evidence || {};
				item.appendChild(el("h3", "", `${original.severity || finding.severity} · ${original.message || finding.message}`));
				appendOriginalFinding(item, original);
				if (finding.effectiveDecision) {
					reviewText(item, "", `${dispositionLabel(finding.effectiveDecision)}${finding.revised ? " · 已确认修订" : ""}\n${finding.decisionReason || ""}`, "review-decision");
					if (finding.severity !== original.severity) {
						reviewText(item, "用户决定后的有效等级", finding.severity);
					}
				} else if (candidate.correctable && !candidate.advisoryOnly) {
					pending++;
					reviewText(item, "", "请在当前宿主的专用确认窗口决定本条意见；面板仅供查阅。", "review-meta");
				}
				body.appendChild(item);
			}
			if (candidate.operatorVerification?.evidence) {
				const details = el("details", "review-details");
				details.appendChild(el("summary", "", "独立核验说明（不替代原反馈）"));
				reviewText(details,"",candidate.operatorVerification.evidence);
				body.appendChild(details);
			}
			report.appendChild(body);
			content.appendChild(report);
		});
		for (const original of action.unadmitted || []) {
			const report = el("details","review-report");
			report.open = true;
			report.appendChild(el("summary","",`${title} · 原结论 ${original.status} · ${original.admission === "PENDING" ? "等待接纳" : "未接纳，原文保留"}`));
			const body = el("div","review-report-body");
			reviewText(body,"需求版本",original.requirementRevision,"review-meta");
			reviewText(body,"原结论",original.message);
			for (const finding of original.findings || []) {
				const item = el("section", "review-finding");
				item.appendChild(el("h3", "", `${finding.severity} · ${finding.message}`));
				appendOriginalFinding(item, finding);
				body.appendChild(item);
			}
			reviewText(body,"接纳说明",original.reason);
			report.appendChild(body);
			content.appendChild(report);
		}
	}
	$("#reviewCount").textContent = pending ? String(pending) : "";
	$("#reviewStatus").textContent = requirementAsk ? "需求变更等待确认。请回到对话了解当前问题和具体改法，沿原入口决定；完整材料保留可查。" : reviewDocument ? pending ? `有 ${pending} 条意见等待你在当前宿主的专用确认窗口决定。相关后续工作暂停，其他已授权工作继续。` : "以下为程序保存的原始审查反馈及用户处置。" : "选择一个流程后，即可查看产品审和技术审的完整反馈。";
	if (reviewDocument && !content.children.length) {
		content.appendChild(el("p", "review-meta", "尚无产品审或技术审报告。关闭的审查节点不会自动开启。"));
	}
}
async function loadReviews() {
	const run = selectedRun(), context = run?.runId || "", seq = ++reviewRequest;
	if (reviewContext !== context) {
		reviewContext = context;
		reviewDocument = null;
		reviewSignature = "";
		renderReviews();
	}
	if (!context || gone) {
		return;
	}
	try {
		const value = await api.get("/api/reviews?root="+encodeURIComponent(BOOT.root)+"&runId="+encodeURIComponent(context));
		if (gone || seq !== reviewRequest || context !== selectedRun()?.runId) {
			return;
		}
		reviewDocument = value;
		const signature = JSON.stringify([value.review,value.pendingRequirementAsk]);
		if (signature !== reviewSignature) {
			reviewSignature = signature;
			renderReviews();
		}
		let fresh = false;
		if (value.pendingRequirementAsk) {
			const key = context+":"+value.pendingRequirementAsk.requestId;
			if (!reviewSeen.has(key)) {
				reviewSeen.add(key);
				fresh = true;
			}
		}
		for (const action of value.review?.actions || []) {
			for (const report of [...action.candidates || [], ...action.unadmitted || []]) {
				const key = context+":"+(report.resultDigest || report.dispatchId);
				if (!reviewSeen.has(key)) {
					reviewSeen.add(key);
					fresh = true;
				}
			}
		}
		if (fresh) {
			openReview(false);
		}
	} catch(error) {
		if (seq === reviewRequest) {
			$("#reviewStatus").textContent = "读取失败，将自动重试：" + error.message;
		}
	}
}
{
	$("#reviewBtn").onclick = () => {
		if (!$("#reviewPanel").hidden) {
			closeReview();
		}
		else {
			openReview();
			void loadReviews();
		}
	};
	$("#reviewClose").onclick = closeReview;
}

// ---------- dialog ----------
function trapModalTab(e, root) {
	if (e.key !== "Tab" || e.defaultPrevented || root !== [...document.querySelectorAll(".dlgwrap,.gedwrap")].pop()) {
		return;
	}
	const controls = [...root.querySelectorAll("button,input,textarea,select")].filter(c => !c.disabled && c.getClientRects().length);
	const first = controls[0], last = controls[controls.length - 1];
	if (!controls.length) {
		e.preventDefault();
		root.firstElementChild.focus();
	}
	else if (!controls.includes(document.activeElement) || (e.shiftKey ? document.activeElement === first : document.activeElement === last)) {
		e.preventDefault();
		(e.shiftKey ? last : first).focus();
	}
}

function dlg({ title, msg, input, ok = "确定", cancel = "取消", extra, danger }) {
	const opener = document.activeElement;
	return new Promise(res => {
		const ov = el("div", "dlgwrap");
		ov.tabIndex = -1;
		const box = el("div", "dlg");
		box.tabIndex = -1;
		box.appendChild(el("div", "t", title));
		if (msg) {
			box.appendChild(el("div", "m", msg));
		}
		let inp = null;
		if (input !== undefined) {
			inp = document.createElement("input");
			inp.type = "text";
			inp.value = input;
			box.appendChild(inp);
		}
		const err = el("div", "e");
		box.appendChild(err);
		const bs = el("div", "bs");
		const done = v => {
			ov.remove();
			if (opener?.isConnected) {
				opener.focus();
			}
			res(v);
		};
		const cancelB = el("button", "b", cancel);
		cancelB.onclick = () => done(extra ? false : undefined);
		bs.appendChild(cancelB);
		if (extra) {
			const eb = el("button", "b", extra);
			eb.onclick = () => done("extra");
			bs.appendChild(eb);
		}
		const okB = el("button", "b " + (danger ? "dan" : "pri"), ok);
		okB.onclick = () => {
			const v = inp ? inp.value.trim() : true;
			if (inp && !v) {
				err.textContent = "名称不能为空";
				return;
			}
			done(v);
		};
		bs.appendChild(okB);
		box.appendChild(bs);
		ov.appendChild(box);
		document.body.appendChild(ov);
		if (inp) {
			setTimeout(() => {
				inp.focus();
				inp.select();
			});
		}
		ov.addEventListener("keydown", e => {
			trapModalTab(e, ov);
			if (e.key === "Enter") {
				okB.click();
			}
			if (e.key === "Escape") {
				done(undefined);
			}
		});
	});
}
function showClosed(text) {
	document.body.textContent = "";
	document.body.appendChild(el("div", "closed", text));
}

// A superseded intake ends this selection: the page stops its heartbeat, so
// the window closes at expiry and the waiting precheck returns.
function showSuperseded(reason) {
	gone = true;
	closing = true;
	showClosed("受理候选已失效：" + (reason || "未知原因") + "。本次选择已结束，窗口将自动关闭；请回到对话重新预检后再选择。");
}

// ---------- polling / window lifecycle ----------
// A restarted service listens on a new address with a new token this window
// cannot know, so a poll-failure streak past POLL_DEAD_MS can never recover:
// the poll switches to the closed state instead of retrying forever.
const POLL_DEAD_MS = 30000;
async function pollWindow() {
	if (!BOOT.window) {
		return;
	}
	const w = await api.get("/api/window?window=" + BOOT.window);
	winInfo = w;
	if (!w.open) {
		gone = true;
		const r = w.result || {};
		if (r.status === "selected") {
			showClosed("已选择「" + (r.configuration || "") + "」。");
		}
		else {
			showClosed("窗口会话已结束" + (r.reason ? "：" + r.reason : "。"));
		}
		return;
	}
	if (w.result && w.result.status === "superseded") {
		showSuperseded(w.result.reason);
	}
}
async function poll() {
	if (gone) {
		return;
	}
	try {
		const prevRev = state && state.revisions;
		await loadState();
		await selectInitialRun();
		downSince = 0;
		ensureDraft();
		lastLoadError = "";
		if (prevRev && JSON.stringify(prevRev) !== JSON.stringify(state.revisions)) {
			await onRevisionsChanged(layersChanged(state));
		}
		if (runID && selectedRunTerminal()) {
   await api.post("/api/window/run",{window:BOOT.window,runId:""});
   settleTerminal();
   render();
   banner("运行已结束，已切换到配置库；当前草稿保留。",null,true);
  }
		await pollWindow();
		if (!gone) {
			// A redraw replaces the elements a click is about to land on.
			if (JSON.stringify([state, winInfo]) !== drawn) {
				render();
			} else {
				renderInspector(); // content its focused field held back
			}
			await loadRequirement();
			await loadReviews();
		}
	} catch (e) {
		if (!downSince) {
			downSince = Date.now();
		}
		if (Date.now() - downSince >= POLL_DEAD_MS) {
			gone = true;
			showClosed("面板服务已停止（连接持续失败），此窗口可关闭。");
			return;
		}
		if (e.message !== lastLoadError) {
			lastLoadError = e.message;
			banner("状态读取失败（保留当前草稿，将持续重试）：" + e.message, null, false);
		}
	}
}
// The selected run ended with no other live run: keep the draft while the
// edited configuration still exists; once it is gone the displayed value is a
// fresh load of the active configuration, not a user draft.
function settleTerminal() {
 runID = "";
 BOOT.mode = "library";
	if (editing && option(editing)) {
		return;
	}
	editing = state.active;
	const o = option(editing);
	if (o) {
		setDraft(o);
		dirty = false;
		editingScope = o.scope || "project";
	}
}
async function heartbeat() {
	if (gone || !BOOT.window) {
		return;
	}
	try {
		await api.post("/api/window/heartbeat", { window: BOOT.window });
	} catch (e) {
		if (String(e.message).includes("404") || String(e.message).includes("unknown window")) {
			gone = true;
			showClosed("窗口会话已结束。");
		}
	}
}
window.addEventListener("beforeunload", e => {
	if ((dirty || nodeEdits || gateEditor?.changed()) && !closing) {
		e.preventDefault();
		e.returnValue = "";
	}
});

// ---------- footer actions ----------
function renderFooter() {
	const m = $("#msg"), a = $("#apply"), s = $("#save");
	m.textContent = "";
	const run = selectedRun();
	if (BOOT.mode === "intake") {
		a.textContent = "选择并启动";
		const intake = winInfo && winInfo.intake;
		const versions = intake ? `需求 ${intake.requirementSource} · ${intake.requirementRevision.slice(0, 12)}；方案 ${winInfo.solutionSource} · ${intake.solutionRevision.slice(0, 12)}${winInfo.baseline ? `；起始版本 ${winInfo.baseline}` : ""}` : "";
		const revisions = baselineRev || state.revisions;
		const configVersions = Object.entries(revisions || {}).map(([scope, revision]) => scope + " · " + revision.slice(0, 12)).join("；");
		m.textContent = dirty ? "有未保存修改，选择前须先保存为具名配置" : `以「${editing}」与当前需求、方案启动。${versions}；配置版本 ${configVersions}`;
		m.title = intake ? `需求 ${intake.requirementRevision}；方案 ${intake.solutionRevision}；配置 ${JSON.stringify(revisions)}` : "";
		s.textContent = "保存";
		s.style.display = "";
		return;
	}
	if (run) {
		s.style.display = "none";
		a.textContent = dirty ? "保存并应用" : "应用";
		if (dirty) {
			m.textContent = "有未保存的修改，保存后从下一节点边界生效";
		}
		else if (editing === run.configuration) {
			m.textContent = `本次 run 正在使用「${editing}」`;
		}
		else {
			m.textContent = `选中 run 使用的是「${run.configuration}」，编辑「${editing}」不影响它`;
		}
		return;
	}
	s.style.display = "";
	s.textContent = "保存";
	a.textContent = dirty ? "保存并应用" : "应用";
	if (dirty) {
		m.textContent = "有未保存的修改，保存后生效";
	}
	else {
		m.textContent = state.active === editing ? `「${editing}」是当前启用配置` : `当前启用的是「${state.active}」`;
	}
}
async function doSelect() {
	try {
		const r = await api.post("/api/window/select", { window: BOOT.window, configuration: editing, expected: baselineRev || state.revisions });
		const res = r.result || {};
		if (res.status === "superseded") {
			showSuperseded(res.reason);
			return;
		}
		if (res.status && res.status !== "selected") {
			toast(res.reason || res.status);
			return;
		}
		closing = true;
		showClosed("已选择「" + editing + "」。本次选择已决定按当前需求、方案和配置启动。");
	} catch (e) {
		toast(e.message);
	}
}
$("#apply").onclick = async () => {
	await finishNodeEdits();
	if (BOOT.mode === "intake") {
		if (dirty) {
			const r = await dlg({ title: "先保存", msg: "「选择并启动」只提交已保存的具名配置。", ok: "保存并继续", cancel: "取消" });
			if (r !== true) {
				return;
			}
			pendingDo = doSelect;
			openSaveMode();
			return;
		}
		await doSelect();
		return;
	}
	if (dirty) {
		openSaveMode();
		return;
	}
	const run = selectedRun();
	if (run) {
		if (editing === run.configuration) {
			toast(`「${editing}」已是该 run 的生效配置`);
		}
		else {
			toast(`该 run 绑定的是「${run.configuration}」，运行中不能换绑——请直接编辑那份配置。`);
		}
		return;
	}
	if (editing === state.active) {
		toast(`「${editing}」已是当前启用配置`);
	}
	else {
		toast(`当前启用的是「${state.active}」；在列表里用「设为默认」切换。`);
	}
};
// Internal close posts the window close; it runs through the same dirty guard.
$("#winClose").onclick = async () => {
	if (gateEditor && !await gateEditor.close()) {
		return;
	}
	await guardDirtyThen(async () => {
		closing = true;
		try {
			await api.post("/api/window/close", { window: BOOT.window });
		} catch (e) { /* already gone */ }
		showClosed("已关闭。");
	});
};

// ensureDraft initializes the browser draft once real state arrives; it runs
// on every poll so a config repaired after a failed startup loads in place.
let drafted = false;
function ensureDraft() {
	if (drafted || !state) {
		return;
	}
	const run = selectedRun();
	editing = (run && run.configuration) || state.active || ((state.configurations || [])[0] || {}).name || BUILTIN;
	const o = option(editing);
	editingScope = (o && o.scope) || "project";
	setDraft(o);
	drafted = true;
}

async function init() {
	if (!BOOT.window) {
		showClosed("窗口参数缺失或已过期。");
		return;
	}
	$("#projectRoot").textContent = BOOT.root || "";
	$("#projectRoot").title = BOOT.root || "";
	try {
		const w = await api.get("/api/window?window=" + BOOT.window);
		winInfo = w;
		BOOT.mode = w.mode || BOOT.mode;
	} catch (e) {
		showClosed("窗口不存在或已关闭。");
		return;
	}
	if (winInfo.result && winInfo.result.status === "superseded") {
		showSuperseded(winInfo.result.reason);
		return;
	}
	// Heartbeat and polling run even when the first state read fails, so a
	// broken configuration file shows its real error and recovers after repair.
	setInterval(poll, 2000);
	setInterval(heartbeat, 2000);
	try {
		await loadState();
		await selectInitialRun();
	} catch (e) {
		lastLoadError = e.message;
		banner("状态读取失败（修复配置文件后自动恢复）：" + e.message, null, false);
		openDrawer();
		return;
	}
	ensureDraft();
	baselineRev = state.revisions;
	void loadReviews();
	openDrawer();
	render();
	fitContent(0);
}
init();
