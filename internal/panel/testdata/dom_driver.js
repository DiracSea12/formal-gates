// Test adapter for browser-side semantic assertions.
function draftView(configuration = {}, disabled = ["qa-blackbox", "qa-whitebox"]) {
	return { configuration, enabledNodes: Object.fromEntries(RESP.map(({id}) => [id, !disabled.includes(id)])) };
}
async function editNode(configuration, node, enabled) {
	return api.post("/api/configurations", {root: BOOT.root, operation: "draft-node", candidate: configuration, node, enabled});
}
const panelSemantics = { modelText, RESP, setSel, nodeEnabled, roundKey, roundOf, setRound, execOf, setExec, gatesAll, configurationSignature, matchingConfiguration, isBuiltin, layersChanged, selectedRun, selectedRunTerminal, settleTerminal, buildGraph, scopeLabel, optionsFor, optCache, sigOptKey, fillEfforts, nodeStatusText, optionsErrorText, optionsErrorEl, shortRunId, runLabel, runRef, currentName, poll, POLL_DEAD_MS, NODE_W,
		env: {
			get state() {
				return state;
			}, set state(v) {
				state = { roundDefaults: state?.roundDefaults, ...v };
			},
			get winInfo() {
				return winInfo;
			}, set winInfo(v) {
				winInfo = v;
			},
			get runID() {
				return runID;
			}, set runID(v) {
				runID = v;
			},
			get editing() {
				return editing;
			}, set editing(v) {
				editing = v;
			},
			get sel() {
				return sel;
			}, set sel(v) {
				sel = v;
			},
			get editingScope() {
				return editingScope;
			}, set editingScope(v) {
				editingScope = v;
			},
			get work() {
				return work;
			}, set work(v) {
				setDraft(draftView(v));
			},
			get dirty() {
				return dirty;
			}, set dirty(v) {
				dirty = v;
			},
			get baselineRev() {
				return baselineRev;
			}, set baselineRev(v) {
				baselineRev = v;
			},
			get gone() {
				return gone;
			}, set gone(v) {
				gone = v;
			},
			get downSince() {
				return downSince;
			}, set downSince(v) {
				downSince = v;
			},
		},
	};
// DOM-driving script appended to /app.js by the ui_dom_test middleware only.
// It exercises real user event flows and reports PASS/FAIL/SKIP lines into a
// <pre id="domresult"> node that --dump-dom serializes. A line is a result
// only when its predicate was actually evaluated.
(async () => {
const results = [];
let step="init";
const renderResults = () => {
	let p = q("#domresult");
	if (!p) {
		p = document.createElement("pre");
		p.id = "domresult";
		document.body.appendChild(p);
	}
	p.textContent = "RESULT\n" + results.join("\n");
};
const ok = (n, c) => {
	results.push((c ? "PASS" : "FAIL") + " " + n);
	renderResults();
};
const skip = n => {
	results.push("SKIP " + n);
	renderResults();
};
const sleep = ms => new Promise(r => setTimeout(r, ms));
const stateURL = "/api/state?root=" + encodeURIComponent(BOOT.root);
const pace = () => fetch(stateURL).catch(() => {});
const until = async (fn, n = 120) => {
	for (let i = 0; i < n; i++) {
		const v = await fn();
		if (v) {
			return v;
		}
		await pace();
		await sleep(50);
	}
	return null;
};
const untilReal = async (fn, n) => {
	for (let i = 0; i < n; i++) {
		const v = await fn();
		if (v) {
			return v;
		}
		await pace();
		await pace();
		await sleep(50);
	}
	return null;
};
const must = async (fn, name, n = 120) => {
	const v = await until(fn, n);
	ok(name, !!v);
	return v;
};
const q = s => document.querySelector(s);
const row = name => [...document.querySelectorAll(".cfg")].find(r => {
	const n = r.querySelector(".n span");
	return n && n.textContent === name;
});
const click = e => e && e.dispatchEvent(new MouseEvent("click", { bubbles: true }));
const fire = (e, t) => e.dispatchEvent(new Event(t, { bubbles: true }));
const setVal = (e, v) => {
	const p = Object.getPrototypeOf(e);
	const d = Object.getOwnPropertyDescriptor(p, "value");
	d.set.call(e, v);
	fire(e, "input");
};
const btn = (root, text) => root && [...root.querySelectorAll("button")].find(b => b.textContent.trim().startsWith(text));
const esc = () => document.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape", bubbles: true }));
const fin = () => {
	results.push("END");
	renderResults();
};
const state = async () => (await fetch(stateURL)).json();
const ready = () => fetch("/__ready", { method: "POST" }).catch(() => {});
const nodeByResp = resp => document.querySelector('.node[data-resp="' + resp + '"]');
const pickShown = () => {
	const a = q("#apply");
	return a && a.style.display !== "none" && a.textContent === "选择并启动";
};
const dirtyShown = () => {
	const d = q("#dirtyBadge");
	return d && d.style.display !== "none";
};
const insideViewport = (elm, name) => {
	if (!elm) {
		ok(name + " present", false);
		return;
	}
	const r = elm.getBoundingClientRect();
	ok(name + " fully inside viewport (L" + Math.round(r.left) + " T" + Math.round(r.top) + " R" + Math.round(r.right) + " B" + Math.round(r.bottom) + ")", r.left >= -1 && r.top >= -1 && r.right <= window.innerWidth + 1 && r.bottom <= window.innerHeight + 1);
};

const params = new URLSearchParams(location.search);

try {
if (params.get("probe") === "gatedeleteconflict") {
 await must(() => nodeByResp("product-review") && q("#cfgTitle").textContent === "工作", "configuration is ready");
 setRound(work, "product-review", 4);
 change();
 await must(() => dirtyShown(), "unrelated local draft is dirty");
 ok("local draft changes its own limit", roundOf(work, "product-review") === 4);
 click(nodeByResp("gate"));
 const entry = await until(() => [...document.querySelectorAll(".gate-entry")].find(x => x.textContent.includes("custom")));
 click(btn(entry, "删除"));
 click(btn(await until(() => q(".dlg")), "删除"));
 await must(() => conflictActive && q("#banner").textContent.includes("别处被修改"), "post-delete concurrent settings change is reported");
 ok("dirty draft preserves original limit", roundOf(work, "product-review") === 4 && dirtyShown());
 const persisted = (await state()).configurations.find(c => c.name === "工作").configuration;
 ok("external configuration write remains intact", persisted.roundLimits["product-review"] === 5 && !persisted.gates.includes("custom"));
 fin();
 return;
}

if (params.get("probe") === "gatesources") {
 await must(() => nodeByResp("gate"), "gate node appears");
 click(nodeByResp("gate"));
 const find = id => q('.gate-entry[data-gate="' + id + '"]');
 await must(() => find("quality") && find("complexity-gate") && find("heading-only"), "gate sources rendered");
 const user = find("complexity-gate"), project = find("quality"), empty = find("heading-only");
 if (!user || !project || !empty) {
	fin();
	return;
 }
 ok("user override identifies the builtin source", user.querySelector(".lbadge.user")?.textContent === "用户" && user.querySelector(".otag")?.textContent === "覆盖内置");
 ok("project override identifies the user source", project.querySelector(".lbadge.project")?.textContent === "项目" && project.querySelector(".otag")?.textContent === "覆盖用户层");
 ok("user gate displays its body summary", user.querySelector(".gc-sum")?.textContent === "用户正文摘要。");
 ok("project gate displays its body summary separately from YAML description", project.querySelector(".gc-sum")?.textContent === "项目正文摘要 <b>文本</b>。" && project.querySelector(".gate-description")?.textContent === "项目 YAML 简介。" && !project.querySelector(".gc-sum b"));
 ok("heading-only gate has no summary placeholder", !empty.querySelector(".gc-sum"));
 for (const [name, entry] of [["user", user], ["project", project], ["heading-only", empty]]) {
  const box = entry.getBoundingClientRect();
  ok(name + " entry stays within viewport", box.left >= -1 && box.right <= innerWidth + 1);
  ok(name + " entry keeps checkbox and both actions", !!entry.querySelector('input[type="checkbox"]') && !!btn(entry, "查看/编辑") && !!btn(entry, "删除"));
 }
 fin();
 return;
}

if (params.get("probe") === "gateeditor") {
 await must(() => nodeByResp("gate"), "gate node appears");
 click(nodeByResp("gate"));
 const entry = await until(() => [...document.querySelectorAll(".gate-entry")].find(x => x.textContent.includes("custom")));
 ok("project gate appears", !!entry);
 click(btn(entry, "查看/编辑"));
 const editor = await until(() => q(".ged"));
 const src = editor && editor.querySelector("textarea");
 ok("editor shows the opened source", !!src && src.value.includes("只有正文"));
 if (!src) {
	fin();
	return;
 }
 setVal(src, "# 更新门\n\n<strong>literal</strong>\n");
 click(btn(editor, "预览"));
 ok("preview escapes user HTML", editor.querySelector(".ged-prev").textContent.includes("<strong>literal</strong>") && !editor.querySelector(".ged-prev strong"));
 click(btn(editor, "编辑"));
 click(btn(editor, "保存"));
 await must(() => !gateEditor?.changed() && editor.querySelector(".savedtick").textContent.includes("已保存"), "editor commits original source");
 const saved = await (await fetch("/api/gates?root=" + encodeURIComponent(BOOT.root))).json();
 ok("saved content follows the project root", saved.gates.find(g => g.id === "custom")?.content === "# 更新门\n\n<strong>literal</strong>\n");
 const other = saved.gates.find(g => g.id === "custom");
 await api.post("/api/gates", {root: BOOT.root, operation: "save", id: other.id, layer: other.layer, path: other.path, revision: other.revision, content: "# 另一窗口\n"});
 setVal(src, "unsaved change");
 click(btn(editor, "保存"));
 await must(() => editor.querySelector(".ged-err.show"), "stale source is rejected");
 ok("conflict preserves the unsaved draft", src.value === "unsaved change");
 const external = await (await fetch("/api/gates?root=" + encodeURIComponent(BOOT.root))).json();
 ok("conflict leaves the other write intact", external.gates.find(g => g.id === "custom")?.content === "# 另一窗口\n");
 click(btn(editor, "取消"));
 const guard = await until(() => q(".dlg"));
 ok("unsaved editor has a close guard", !!guard && guard.textContent.includes("未保存"));
 click(btn(guard, "继续编辑"));
 ok("cancel preserves unsaved text", src.value === "unsaved change" && !!q(".ged"));
 click(btn(editor, "取消"));
 click(btn(await until(() => q(".dlg")), "放弃修改"));
 await until(() => !q(".ged"));
 click(await until(() => q(".gnew")));
 const create = await until(() => q(".ged"));
 setVal(create.querySelector('input[aria-label="门 ID"]'), "browser-new");
 setVal(create.querySelector("textarea"), "# 新门\n");
 click(btn(create, "保存"));
 await must(() => !gateEditor?.changed() && create.querySelector(".savedtick").textContent.includes("已保存"), "new gate saves to project");
 click(btn(create, "取消"));
 await until(() => !q(".ged"));
 const newEntry = await until(() => [...document.querySelectorAll(".gate-entry")].find(x => x.textContent.includes("browser-new")));
 ok("new gate is displayed", !!newEntry);
 click(btn(newEntry, "删除"));
 const deletion = await until(() => q(".dlg"));
 ok("delete presents source and consequence", !!deletion && deletion.textContent.includes("项目层"));
 click(btn(deletion, "删除"));
 await must(async () => !(await (await fetch("/api/gates?root=" + encodeURIComponent(BOOT.root))).json()).gates.some(g => g.id === "browser-new"), "confirmed delete removes project gate");
 fin();
 return;
}

if (params.get("probe") === "semantics") {
 await must(() => !!panelSemantics.env.state && !!panelSemantics.env.work && !!panelSemantics.env.editing, "configuration initialized");
 const check = (name,cond) => ok(name,cond);
 const eq = (name,got,want) => check(name,JSON.stringify(got) === JSON.stringify(want));
// Complete draft identity uses configurable values, including inherited choices.
{
	const configuration = {
		qaModes: ["whitebox", "blackbox"], gates: ["quality", "complexity"],
		flowSelection: { disabled: ["repair"] },
		execution: { development: { provider: "codex", options: { speed: "fast", context: "1000" } } },
	};
	const reordered = structuredClone(configuration);
	reordered.qaModes.reverse();
	reordered.gates.reverse();
	reordered.roundLimits = Object.fromEntries(panelSemantics.RESP.filter(n => n.round).map(n => [n.round, n.id.startsWith("qa-") ? 2 : 3]));
	reordered.execution.development = { provider: "codex", model: "", reasoningEffort: "", options: { context: "1000", speed: "fast" } };
	reordered.execution.gate = { options: {} };
	check("configuration identity ignores set order empty maps and explicit default limits", panelSemantics.configurationSignature(configuration) === panelSemantics.configurationSignature(reordered));
	for (const node of panelSemantics.RESP) {
		for (const field of ["provider", "model", "reasoningEffort", "options"]) {
			const changed = structuredClone(configuration);
			panelSemantics.setExec(changed, node.id, { [field]: field === "options" ? { context: "2000" } : "different" });
			check(`${node.id} ${field} difference prevents recognition`, panelSemantics.configurationSignature(configuration) !== panelSemantics.configurationSignature(changed));
		}
		if (!node.switchless) {
			const enabled = draftView(configuration, ["repair"]).enabledNodes;
			const changed = await editNode(configuration, node.id, !enabled[node.id]);
			check(`${node.id} selection difference prevents recognition`, panelSemantics.configurationSignature(configuration, enabled) !== panelSemantics.configurationSignature(changed.configuration, changed.enabledNodes));
		}
		if (node.round) {
			const changed = structuredClone(configuration);
			panelSemantics.setRound(changed, node.id, 4);
			check(`${node.id} round difference prevents recognition`, panelSemantics.configurationSignature(configuration) !== panelSemantics.configurationSignature(changed));
		}
	}
	check("inherited provider differs from explicitly fixed provider", panelSemantics.configurationSignature({}) !== panelSemantics.configurationSignature({ execution: { development: { provider: "codex" } } }));
	check("dynamic all gates differs from an explicit discovered set", panelSemantics.configurationSignature({}) !== panelSemantics.configurationSignature({ gates: ["complexity", "quality"] }));
	check("explicit empty gates differs from dynamic all gates", panelSemantics.configurationSignature({ gates: [] }) !== panelSemantics.configurationSignature({}));
	const rows = ["first", "active", "editing"].map(name => ({ name, ...draftView() }));
	panelSemantics.env.state = { active: "active", configurations: rows, runs: [] };
	panelSemantics.env.runID = "";
	panelSemantics.env.work = {};
	panelSemantics.env.editing = "editing";
	eq("duplicate matches preserve the editing identity", panelSemantics.matchingConfiguration().name, "editing");
	panelSemantics.env.editing = "unsaved";
	eq("duplicate matches prefer active configuration", panelSemantics.matchingConfiguration().name, "active");
	panelSemantics.env.state.runs = [{ runId: "bound", status: "RUNNING", configuration: "first" }];
	panelSemantics.env.runID = "bound";
	eq("duplicate matches prefer selected run binding over active", panelSemantics.matchingConfiguration().name, "first");
	panelSemantics.env.runID = "";
	panelSemantics.env.state.active = "missing";
	eq("duplicate matches fall back to stable library order", panelSemantics.matchingConfiguration().name, "first");
	panelSemantics.env.work = { gates: [] };
	check("unmatched configuration remains a draft", !panelSemantics.matchingConfiguration());
}

// QA edits use the same endpoint as the switch.
{
	let view = await editNode({ flowSelection: { disabled: [] } }, "qa-blackbox", true);
	eq("enabling one QA mode clears the qa flow flag", [view.configuration.flowSelection.disabled, view.configuration.qaModes], [[], ["blackbox"]]);
	check("blackbox enabled, whitebox off", view.enabledNodes["qa-blackbox"] && !view.enabledNodes["qa-whitebox"]);
	view = await editNode(view.configuration, "qa-whitebox", true);
	view = await editNode(view.configuration, "qa-blackbox", false);
	eq("dropping one mode keeps the other", view.configuration.qaModes, ["whitebox"]);
	check("qa stays enabled while a mode remains", view.enabledNodes["qa-whitebox"]);
	view = await editNode(view.configuration, "qa-whitebox", false);
	eq("last mode off disables the qa flow node", view.configuration.flowSelection.disabled, ["qa"]);
	check("qa node off with empty modes", !view.enabledNodes["qa-blackbox"]);
	view = await editNode(view.configuration, "qa-blackbox", true);
	check("re-enable keeps qa enabled", view.enabledNodes["qa-blackbox"]);
}
{
	const configuration = { flowSelection: { disabled: ["qa"] }, qaModes: ["whitebox"] };
	const view = await editNode(configuration, "qa-blackbox", true);
	check("disabled qa beats listed modes", !view.enabledNodes["qa-whitebox"]);
	eq("enabling a mode removes the qa flag", view.configuration.flowSelection.disabled, []);
}

// --- start-readiness maps to the persisted tech-review round key ---
{
	check("start-readiness round key is tech-review", panelSemantics.roundKey("start-readiness") === "tech-review");
	const w = {};
	panelSemantics.setRound(w, "start-readiness", 7);
	eq("round written under tech-review", w.roundLimits, { "tech-review": 7 });
	check("roundOf reads tech-review", panelSemantics.roundOf(w, "start-readiness") === 7);
	check("default round is 3", panelSemantics.roundOf({}, "repair") === 3);
	eq("five responsibilities carry round limits",
		panelSemantics.RESP.filter(n => n.round).map(n => n.round),
		["product-review", "tech-review", "qa-blackbox", "qa-whitebox", "repair"]);
}

// --- gates: null/omitted (all-inclusive) vs explicit list including empty ---
{
	check("omitted gates = all-inclusive", panelSemantics.gatesAll({}));
	check("null gates = all-inclusive", panelSemantics.gatesAll({ gates: null }));
	check("empty list is explicit, not all", !panelSemantics.gatesAll({ gates: [] }));
	check("non-empty list is explicit", !panelSemantics.gatesAll({ gates: ["merge"] }));
}

// --- builtin presentation follows the configuration library source ---
{
	check("default-source configurations are builtin regardless of name", panelSemantics.isBuiltin({ name: "全量路线", source: "default" }));
	check("ordinary saved configurations are not builtin", !panelSemantics.isBuiltin({ name: "工作", source: "/project/config.json", scope: "project" }));
	check("overridden builtin retains its reserved identity", panelSemantics.isBuiltin({ name: "默认", builtin: true, source: "/project/config.json", scope: "project" }));
	eq("builtin scope label comes from source", panelSemantics.scopeLabel({ name: "全量路线", source: "default" }), "内置");
	eq("overridden builtin displays its actual storage scope", panelSemantics.scopeLabel({ name: "默认", builtin: true, source: "/project/config.json", scope: "project" }), "项目层");
}

// --- external revision change detection per layer ---
{
	panelSemantics.env.baselineRev = { user: "u1", project: "p1" };
	eq("no change", panelSemantics.layersChanged({ revisions: { user: "u1", project: "p1" } }), []);
	eq("user layer changed", panelSemantics.layersChanged({ revisions: { user: "u2", project: "p1" } }), ["user"]);
	eq("both layers changed", panelSemantics.layersChanged({ revisions: { user: "u2", project: "p2" } }), ["user", "project"]);
	eq("missing layer reported", panelSemantics.layersChanged({ revisions: {} }), ["user", "project"]);
}

// --- terminal run: draft preserved, editing survives while the config exists ---
{
	panelSemantics.env.state = {
		active: "默认",
		configurations: [
			{ name: "默认", source: "builtin", configuration: { qaModes: null } },
			{ name: "工作", source: "project", configuration: { qaModes: ["whitebox"] } },
		],
		runs: [{ runId: "r1", status: "COMPLETE", configuration: "工作" }],
	};
	panelSemantics.env.runID = "r1";
	panelSemantics.env.editing = "工作";
	setDraft(draftView({ qaModes: ["blackbox"], flowSelection: { disabled: ["gate"] } }, ["gate", "qa-whitebox"]));
	const draft = panelSemantics.env.work;
	panelSemantics.env.dirty = true;
	panelSemantics.settleTerminal();
	check("terminal run keeps dirty draft", panelSemantics.env.dirty && panelSemantics.env.work === draft);
 check("terminal run switches to library mode", panelSemantics.env.runID === "" && BOOT.mode === "library");
	check("editing unchanged while config exists", panelSemantics.env.editing === "工作");
}
{
	panelSemantics.env.state = {
		active: "默认",
		configurations: [{ name: "默认", source: "builtin", ...draftView({ roundLimits: { repair: 9 } }) }],
		runs: [],
	};
	panelSemantics.env.runID = "r1";
	panelSemantics.env.editing = "工作";
	setDraft(draftView({ qaModes: ["blackbox"] }, ["qa-whitebox"]));
	panelSemantics.env.dirty = true;
	panelSemantics.settleTerminal();
	eq("deleted config falls back to active value", panelSemantics.env.work, { roundLimits: { repair: 9 } });
	check("dirty cleared when edited config is gone", !panelSemantics.env.dirty);
	check("editing follows active", panelSemantics.env.editing === "默认");
}
{
	panelSemantics.env.state = {
		runs: [
			{ runId: "r1", status: "COMPLETE", configuration: "工作" },
			{ runId: "r2", status: "RUNNING", configuration: "别的" },
		],
	};
	panelSemantics.env.runID = "r1";
	const run = panelSemantics.selectedRun();
	check("selectedRun returns the picked run", run && run.runId === "r1");
	check("selected run is terminal", panelSemantics.selectedRunTerminal());
	panelSemantics.env.runID = null;
	const live = panelSemantics.selectedRun();
	check("no selection falls back to first live run", live && live.runId === "r2");
}

// --- ordinary nodes toggle through flowSelection only ---
{
	const disabled = await editNode({}, "development", false);
	eq("disable appends id", disabled.configuration.flowSelection.disabled, ["development"]);
	check("gate untouched", panelSemantics.gatesAll(disabled.configuration));
	const enabled = await editNode(disabled.configuration, "development", true);
	eq("re-enable removes id", enabled.configuration.flowSelection.disabled, []);
}

// A route is the engine's current proposal even before confirmation or children.
{
	const flow = { planSource: "draft", planConfirmed: false, planRevision: "initial", developmentBatches: [
		{ id: "api", owner: "server", required: false, deliverable: "接口", requirementPoints: ["AC-001"], subtasks: [{ id: "parse", description: "解析接口请求" }], checkpoint: 1 },
		{ id: "page", owner: "web", required: false, deliverable: "页面", dependsOn: ["api"] },
		{ id: "wire", owner: "master-merge", required: true, deliverable: "联调", dependsOn: ["page"] },
	] };
	panelSemantics.env.state = { runs: [{ runId: "draft", configuration: "工作", flow, nodes: [{ node: "development", running: true }, { node: "product-review", running: true }] }] };
	panelSemantics.env.runID = "draft";
	panelSemantics.env.editing = "工作";
	setDraft(draftView({ flowSelection: { disabled: ["repair", "qa"] }, qaModes: [], execution: { development: { provider: "workbuddy", model: "Hy3", reasoningEffort: "high" } } }, ["repair", "qa-blackbox", "qa-whitebox"]));
	const original = structuredClone(panelSemantics.env.work);
	const g = panelSemantics.buildGraph();
	const edge = (a, b) => g.edges.some(e => e.a === a && e.b === b);
	check("draft renders exact project batches before children exist", g.nodes.filter(n => n.resp === "development").map(n => n.key).sort().join() === ["sl-dev-server-api", "sl-dev-web-page", "n-dev-wire"].sort().join());
	eq("draft keeps the canonical unit contract for card and inspector", g.nodes.find(n => n.key === "sl-dev-server-api").batch, flow.developmentBatches[0]);
	check("draft explicitly identifies its source", g.groups.some(gr => gr.label.includes("草案")));
	check("draft explicitly says it awaits review", g.groups.some(gr => gr.label.includes("待审路线")));
	check("draft preserves cross-slice batch-gate dependencies", edge("sl-batch-gate-server-api", "sl-dev-web-page"));
	check("merge-owned work follows actual integration", edge("op-merge", "n-dev-wire") && g.nodes.find(n => n.key === "n-dev-wire").x > g.nodes.find(n => n.key === "op-merge").x);
	check("draft has no invented execution status", !g.nodes.some(n => n.sub && /运行中|执行中/.test(n.sub)) && !g.nodes.some(n => n.gateStatus));
	check("plan preparation is not shown as batch execution", g.nodes.filter(n => n.resp === "development").every(n => panelSemantics.nodeStatusText(n.resp, n.gateStatus, n.preview) === null));
	check("draft retains actual review progress", panelSemantics.nodeStatusText("product-review", undefined, g.nodes.find(n => n.resp === "product-review").preview) === "运行中");
	check("draft does not activate disabled QA or repair", !g.nodes.some(n => n.key === "m-qa") && !panelSemantics.nodeEnabled("repair"));
	eq("rendering a route preserves all saved choices", panelSemantics.env.work, original);
	flow.planSource = "proposal";
	flow.developmentBatches.push({ id: "polish", owner: "web", required: false, dependsOn: ["page"] });
	const updated = panelSemantics.buildGraph();
	check("proposal refresh exposes new batch with shared responsibility", updated.nodes.some(n => n.key === "sl-dev-web-polish" && n.resp === "development"));
	check("proposal says that development waits for the decision", updated.groups.some(gr => gr.label.includes("作出决定并完成审查后才开工")));
	check("proposal explicitly identifies its source", updated.groups.some(gr => gr.label.includes("待定计划")));
	flow.planConfirmed = true;
	flow.planSource = "confirmed";
	check("confirmed owner plan is visible before child creation", panelSemantics.buildGraph().nodes.some(n => n.key === "sl-dev-server-api"));
	panelSemantics.env.state.runs[0].slices = [{ id: "server", flow: { planConfirmed: true, developmentBatches: [{ id: "api", required: true, status: "ISSUED", running: true, gate: { status: "QUEUED" } }] } }];
	const executing = panelSemantics.buildGraph();
	check("real child progress replaces the planned slice status", executing.nodes.find(n => n.key === "sl-dev-server-api").sub === "运行中" && executing.nodes.find(n => n.key === "sl-batch-gate-server-api").gateStatus === "QUEUED");
	check("confirmed plan does not retain draft labels", !executing.groups.some(gr => /待审路线|待定计划/.test(gr.label)));
	check("confirmed plan explicitly identifies its source", executing.groups.some(gr => gr.label === "已确认拓扑"));
	panelSemantics.env.state = { runs: [] };
	panelSemantics.env.runID = "";
	panelSemantics.env.winInfo = { mode: "intake", flow };
	check("intake renders its own canonical route", panelSemantics.buildGraph().nodes.some(n => n.key === "sl-dev-web-polish"));
	panelSemantics.env.winInfo = null;
	const empty = panelSemantics.buildGraph();
	check("missing draft has one pending development responsibility", empty.nodes.filter(n => n.resp === "development").length === 1 && empty.nodes.some(n => n.label.includes("待拟定")));
	check("missing draft invents no slices or merge", !empty.nodes.some(n => n.key.startsWith("sl-") || n.key === "op-merge"));
}

// A child owns execution facts; the parent keeps global topology relationships.
for (const checkpoints of [1, 2]) {
	const api = { id: "api", owner: "server", required: false, deliverable: "接口", checkpoint: 1, parallelWith: ["page"] };
	const page = { id: "page", owner: "web", required: false, deliverable: "页面", checkpoint: 2, parallelWith: ["api"], requirementPoints: ["AC-001"], subtasks: [{ id: "render", description: "渲染页面" }], contextCost: "页面共享工作区" };
	const parent = { planConfirmed: true, planSource: "confirmed", developmentBatches: [api, page] };
	const child = { planConfirmed: true, planSource: "confirmed", developmentBatches: [
		{ id: "page", owner: "web", required: true, deliverable: "页面", status: "ISSUED", running: true, gate: { status: "QUEUED" }, ...(checkpoints === 2 ? { checkpoint: 1 } : {}) },
	] };
	if (checkpoints === 2) {
		api.parallelWith = ["page", "guide", "polish"];
		page.parallelWith = ["api", "guide"];
		parent.developmentBatches.push({ id: "guide", owner: "documentation", required: false, deliverable: "操作说明", checkpoint: 3, parallelWith: ["api", "page", "polish"] });
		parent.developmentBatches.push({ id: "polish", owner: "web", required: false, deliverable: "页面细节", dependsOn: ["page"], checkpoint: 4, parallelWith: ["api", "guide"] });
		child.developmentBatches.push({ id: "polish", owner: "web", required: true, deliverable: "页面细节", dependsOn: ["page"], checkpoint: 2, status: "QUEUED", running: false, waitingReason: "polish 等待 page 通过门", gate: { status: "QUEUED" } });
	}
	panelSemantics.env.state = { runs: [{ runId: "parent-route", configuration: "工作", flow: parent }] };
	panelSemantics.env.runID = "parent-route";
	panelSemantics.env.editing = "工作";
	panelSemantics.env.work = {};
	const before = panelSemantics.buildGraph().nodes.find(n => n.key === "sl-dev-web-page").batch;
	eq("parent route shows its original checkpoint before child confirmation " + checkpoints, before.checkpoint, 2);
	panelSemantics.env.state.runs[0].slices = [{ id: "web", runId: "child-route", flow: child }];
	const graph = panelSemantics.buildGraph();
	const current = graph.nodes.find(n => n.key === "sl-dev-web-page").batch;
	eq("child confirmation preserves the parent's complete unit contract " + checkpoints, current, { ...page, required: true, status: "ISSUED", running: true, waitingReason: undefined, gate: { status: "QUEUED" } });
	check("child confirmation overlays actual runtime progress " + checkpoints, current.running && current.status === "ISSUED" && current.gate.status === "QUEUED");
	if (checkpoints === 2) {
		const next = graph.nodes.find(n => n.key === "sl-dev-web-polish").batch;
		eq("compressed child checkpoints retain global segment numbering", next.checkpoint, 4);
		eq("child progress retains global independent units", next.parallelWith, ["api", "guide"]);
		check("parent dependency edges remain attached to the original unit gate", graph.edges.some(e => e.a === "sl-batch-gate-web-page" && e.b === "sl-dev-web-polish"));
	}
	panelSemantics.env.state = structuredClone(panelSemantics.env.state);
	eq("reopening the parent keeps its topology and child progress " + checkpoints, panelSemantics.buildGraph().nodes.find(n => n.key === "sl-dev-web-page").batch, current);
	panelSemantics.env.state = { runs: [{ runId: "child-route", configuration: "工作", flow: child }] };
	panelSemantics.env.runID = "child-route";
	eq("an independently viewed child uses its own local plan " + checkpoints, panelSemantics.buildGraph().nodes.find(n => n.key === "n-dev-page").batch, child.developmentBatches[0]);
}
panelSemantics.env.state = { runs: [] };
panelSemantics.env.runID = "";

// Unit runtime display consumes its own native activity and dependency reason.
{
	panelSemantics.env.state = { runs: [{ runId: "unit-progress", configuration: "工作", nodes: [{ node: "development", running: true }], flow: {
		planConfirmed: true, planSource: "confirmed", developmentBatches: [
			{ id: "parse", required: true, status: "ISSUED", running: true, deliverable: "解析输入" },
			{ id: "output", required: true, status: "QUEUED", running: false, dependsOn: ["parse"], waitingReason: "output 等待 parse 通过门", deliverable: "输出结果" },
			{ id: "help", required: true, status: "ISSUED", running: false, deliverable: "命令帮助" },
		],
	} }] };
	panelSemantics.env.runID = "unit-progress";
	panelSemantics.env.editing = "工作";
	panelSemantics.env.work = {};
	const g = panelSemantics.buildGraph();
	const parse = g.nodes.find(n => n.key === "n-dev-parse"), output = g.nodes.find(n => n.key === "n-dev-output"), help = g.nodes.find(n => n.key === "n-dev-help");
	eq("issued unit with a live call is shown running", panelSemantics.nodeStatusText(parse.resp, parse.gateStatus, parse.preview, parse.batch), "运行中");
	eq("dependent unit stays waiting while its sibling runs", panelSemantics.nodeStatusText(output.resp, output.gateStatus, output.preview, output.batch), "等待");
	check("waiting unit gives the engine's real reason", output.sub === "output 等待 parse 通过门");
	eq("stopped call does not inherit a sibling's running label", panelSemantics.nodeStatusText(help.resp, help.gateStatus, help.preview, help.batch), "已派发");
	panelSemantics.env.state = { runs: [] };
	panelSemantics.env.runID = "";
}

// --- buildGraph: anchors, real batches, slice graphs, merge operation ---
{
	panelSemantics.env.state = { runs: [] };
	panelSemantics.env.runID = "";
	panelSemantics.env.editing = "默认";
	panelSemantics.env.work = { flowSelection: { disabled: ["qa"] }, qaModes: [] };
	const g = panelSemantics.buildGraph();
	const resps = new Set(g.nodes.map(n => n.resp).filter(Boolean));
	check("all seven anchors visible with both QA off", panelSemantics.RESP.every(r => resps.has(r.id)));
	check("merge QA absent when both QA modes off", !g.nodes.some(n => n.key === "m-qa"));
	check("verification->repair edge", g.edges.some(e => e.a === "v-gate" && e.b === "v-repair"));
	check("repair->verification loop edge", g.edges.some(e => e.a === "v-repair" && e.cls === "loop"));
	check("unplanned library does not invent integration", !g.nodes.some(n => n.key === "op-merge"));
	check("pending development remains connected to verification", g.edges.some(e => e.a === "n-start-readiness" && e.b === "n-dev") && g.edges.some(e => e.a === "n-dev" && e.b === "v-gate"));
}
{
	panelSemantics.env.state = { runs: [{
		runId: "r1", status: "RUNNING", configuration: "工作",
		flow: { planConfirmed: true, developmentBatches: [
			{ id: "b1", required: true, status: "TERMINAL", gate: { status: "PASS", selected: ["quality"] } },
			{ id: "b2", required: true, dependsOn: ["b1"], status: "ISSUED", running: true, gate: { status: "QUEUED", selected: ["quality"] } },
			{ id: "sb1", owner: "core", required: false },
			{ id: "sb2", owner: "core", required: false, dependsOn: ["sb1"] },
		], enteredMainlineSlices: ["core"] },
		slices: [{ id: "core", runId: "c1", status: "RUNNING", enteredMainline: true,
			flow: { planConfirmed: true, developmentBatches: [
				{ id: "sb1", required: true, status: "TERMINAL", gate: { status: "PASS", selected: ["quality"] } },
				{ id: "sb2", required: true, dependsOn: ["sb1"], status: "ISSUED", gate: { status: "RUNNING", selected: ["quality"] } },
			] },
		}],
	}] };
	panelSemantics.env.runID = "r1";
	setDraft(draftView({ flowSelection: { disabled: [] }, qaModes: ["whitebox"] }, ["qa-blackbox"]));
	const g = panelSemantics.buildGraph();
	const keys = new Set(g.nodes.map(n => n.key));
	const edge = (a, b) => g.edges.some(e => e.a === a && e.b === b);
	check("rooted master batch hangs off readiness", edge("n-start-readiness", "n-dev-b1"));
	check("master batch gate precedes dependent implementation", edge("n-dev-b1", "n-gate-b1") && edge("n-gate-b1", "n-dev-b2") && !edge("n-dev-b1", "n-dev-b2"));
	check("master batch gate uses its engine status", g.nodes.find(n => n.key === "n-gate-b1").gateStatus === "PASS" && g.nodes.find(n => n.key === "n-gate-b2").gateStatus === "QUEUED");
	check("slice batches rendered from child flow", keys.has("sl-dev-core-sb1") && keys.has("sl-dev-core-sb2"));
	check("slice batch gate precedes dependent implementation", edge("sl-dev-core-sb1", "sl-batch-gate-core-sb1") && edge("sl-batch-gate-core-sb1", "sl-dev-core-sb2") && !edge("sl-dev-core-sb1", "sl-dev-core-sb2"));
	check("slice batch gate uses its engine status", g.nodes.find(n => n.key === "sl-batch-gate-core-sb2").gateStatus === "RUNNING");
	check("slice owns its gate", keys.has("sl-gate-core") && edge("sl-batch-gate-core-sb2", "sl-gate-core"));
	check("slice batches carry no QA", !g.nodes.some(n => n.key.startsWith("sl-") && n.resp && n.resp.startsWith("qa")));
	const merge = g.nodes.find(n => n.key === "op-merge");
	check("merge is a non-configurable operation", !!merge && merge.op === true && !merge.resp);
	check("slice gate feeds merge", edge("sl-gate-core", "op-merge"));
	const mqa = g.nodes.find(n => n.key === "m-qa");
	check("whitebox-first merge QA", !!mqa && mqa.resp === "qa-whitebox");
	check("merge QA parallel to merge gate after merge", edge("op-merge", "m-qa") && edge("op-merge", "m-gate"));
	check("merge QA feeds its verification head", edge("m-qa", "v-qa-w") && edge("m-gate", "v-gate"));
	// Both QA off: merge QA disappears, QA anchors stay.
	panelSemantics.env.work = { flowSelection: { disabled: ["qa"] }, qaModes: [] };
	const g2 = panelSemantics.buildGraph();
	check("both-off removes merge QA", !g2.nodes.some(n => n.key === "m-qa"));
	check("both-off keeps qa anchors", g2.nodes.some(n => n.resp === "qa-blackbox") && g2.nodes.some(n => n.resp === "qa-whitebox"));
	setDraft(draftView({ flowSelection: { disabled: [] }, qaModes: ["blackbox"] }, ["qa-whitebox"]));
	const g3 = panelSemantics.buildGraph();
	check("blackbox merge QA when only blackbox on", g3.nodes.some(n => n.key === "m-qa" && n.resp === "qa-blackbox"));
	panelSemantics.env.runID = "";
	panelSemantics.env.state = { runs: [] };
}
// --- role-explicit labels, the terminal seal node and lane geometry ---
// Pins the canvas structure a user reads: every repeated development box names
// its role, the lane strip clears every node box, the seal is a display-only
// terminal operation right of repair, and each verification head gets exactly
// one return loop edge.
{
	panelSemantics.env.state = { runs: [{
		runId: "r1", status: "RUNNING", configuration: "工作",
		flow: { planConfirmed: true, developmentBatches: [
			{ id: "b1", owner: "core", required: true, status: "TERMINAL" },
			{ id: "b2", required: true, dependsOn: ["b1"], status: "ISSUED", running: true },
		] },
		slices: [{ id: "core", runId: "c1", status: "RUNNING",
			flow: { planConfirmed: true, developmentBatches: [{ id: "sb1", required: true, status: "ISSUED" }] } }],
	}] };
	panelSemantics.env.runID = "r1";
	setDraft(draftView({ flowSelection: { disabled: [] }, qaModes: ["blackbox"] }, ["qa-whitebox"]));
	const g = panelSemantics.buildGraph();
	const node = key => g.nodes.find(n => n.key === key) || {};
	eq("master batch label names its role", node("n-dev-b1").label, "开发批次 b1");
	eq("slice batch label names its role", node("sl-dev-core-sb1").label, "开发分片 core · 批次 sb1");
	eq("slice gate label names its role", node("sl-gate-core").label, "开发分片 core · 分片门");
	eq("slice lane header names its role", (g.groups[0] || {}).label, "开发分片 core");
	eq("owned batch subtitle keeps its parts", node("n-dev-b1").sub, "core · 已完成");
	eq("batch subtitle without an owner has no leading separator", node("n-dev-b2").sub, "运行中");
	check("lane strips clear every node box", g.groups.every(gr =>
		g.nodes.every(n => n.y >= gr.y + gr.h || n.x >= gr.x + gr.w || n.x + panelSemantics.NODE_W <= gr.x)));
	check("lane strips are readable header bands", g.groups.every(gr => gr.h === 26 && gr.y >= 0));
	const seal = node("v-seal");
	check("seal node is the terminal operation", seal.op === true && seal.terminal === true && seal.resp === "" && seal.label === "封板 Seal" && seal.sub === "终态操作 · 不可配置");
	check("repair feeds the seal node", g.edges.some(e => e.a === "v-repair" && e.b === "v-seal"));
	check("seal sits right of the repair node", seal.x > node("v-repair").x);
	eq("every verification head gets one return loop edge", g.edges.filter(e => e.cls === "loop").map(e => e.b).sort(), ["v-gate", "v-qa-b"]);
	panelSemantics.env.runID = "";
	panelSemantics.env.state = { runs: [] };
	const pending = panelSemantics.buildGraph();
	check("unplanned library has no fictitious slice labels", !pending.nodes.some(n => n.key.startsWith("sl-")));
	check("unplanned library retains the shared gate responsibility", pending.nodes.some(n => n.resp === "gate"));
	check("pending route shows the terminal seal node", pending.nodes.some(n => n.key === "v-seal" && n.op && n.terminal));
}
// Child plans own their batch identifiers, including names shared with siblings.
{
	panelSemantics.env.state = { runs: [{ runId: "scoped", configuration: "工作",
		flow: { planConfirmed: true, developmentBatches: [
			{ id: "command", required: true },
			{ id: "core-plan", owner: "core", required: false },
			{ id: "tooling-plan", owner: "tooling", required: false },
		] },
		slices: ["core", "tooling"].map(id => ({ id, flow: { planConfirmed: true, developmentBatches: [
			{ id: "command", required: true },
			{ id: "confirm", required: true, dependsOn: ["command"] },
		] } })),
	}] };
	panelSemantics.env.runID = "scoped";
	panelSemantics.env.work = { flowSelection: { disabled: [] }, qaModes: [] };
	const graph = panelSemantics.buildGraph();
	const edge = (a, b) => graph.edges.some(e => e.a === a && e.b === b);
	for (const id of ["core", "tooling"]) {
		check("child root retains its scoped entry " + id, edge("n-start-readiness", "sl-dev-" + id + "-command"));
		check("child dependency stays inside its own plan " + id, edge("sl-batch-gate-" + id + "-command", "sl-dev-" + id + "-confirm"));
		check("child tail reaches its own slice gate " + id, edge("sl-batch-gate-" + id + "-confirm", "sl-gate-" + id));
		check("independent child does not wait on the main batch " + id, !edge("n-gate-command", "sl-dev-" + id + "-command"));
	}
	check("sibling-local names create no undeclared cross-slice edge", !graph.edges.some(e => e.a.startsWith("sl-batch-gate-core-") && e.b.startsWith("sl-dev-tooling-") || e.a.startsWith("sl-batch-gate-tooling-") && e.b.startsWith("sl-dev-core-")));
	check("parallel main branch reaches the integration join", edge("n-gate-command", "op-merge"));
	panelSemantics.env.state = { runs: [{ runId: "draft-dependencies", flow: { planConfirmed: false, planSource: "draft", developmentBatches: [
		{ id: "base", required: true },
		{ id: "api", owner: "core", required: false, dependsOn: ["base"] },
		{ id: "page", owner: "web", required: false, dependsOn: ["api"] },
		{ id: "independent", owner: "storage", required: false },
	] } }] };
	panelSemantics.env.runID = "draft-dependencies";
	const planned = panelSemantics.buildGraph();
	const dependency = (a, b) => planned.edges.some(e => e.a === a && e.b === b);
	check("explicit parent-plan dependency connects main and slice", dependency("n-gate-base", "sl-dev-core-api"));
	check("explicit parent-plan dependency connects slice owners", dependency("sl-batch-gate-core-api", "sl-dev-web-page"));
	check("dependency-free draft slice starts in parallel", dependency("n-start-readiness", "sl-dev-storage-independent") && !dependency("n-gate-base", "sl-dev-storage-independent"));
	panelSemantics.env.runID = "";
	panelSemantics.env.state = { runs: [] };
}

// Cross-slice dependency must resolve even when the depended-on slice sorts later.
{
	panelSemantics.env.state = { runs: [{
		runId: "r1", status: "RUNNING", configuration: "工作",
		flow: { planConfirmed: true, developmentBatches: [
			{ id: "mb", owner: "master-merge", required: true },
			{ id: "za", owner: "z", required: false },
			{ id: "ab", owner: "a", required: false, dependsOn: ["za"] },
		] },
		slices: [
			{ id: "a", runId: "ca", status: "RUNNING", flow: { planConfirmed: true, developmentBatches: [{ id: "ab", required: true, dependsOn: ["za"], status: "QUEUED" }] } },
			{ id: "z", runId: "cz", status: "RUNNING", flow: { planConfirmed: true, developmentBatches: [{ id: "za", required: true, status: "TERMINAL" }] } },
		],
	}] };
	panelSemantics.env.runID = "r1";
	panelSemantics.env.work = { flowSelection: { disabled: [] }, qaModes: [] };
	const g = panelSemantics.buildGraph();
	check("forward cross-slice gate edge resolves", g.edges.some(e => e.a === "sl-batch-gate-z-za" && e.b === "sl-dev-a-ab"));
	panelSemantics.env.runID = "";
	panelSemantics.env.state = { runs: [] };
}

// Independent batches have their own gates and retain parallel readiness.
{
	panelSemantics.env.state = { runs: [{ runId: "parallel", configuration: "工作", flow: { planConfirmed: true, developmentBatches: [
		{ id: "left", required: true, gate: { status: "DISABLED", selected: [] } },
		{ id: "right", required: true, gate: { status: "NOT_APPLICABLE", selected: [] } },
	] } }] };
	panelSemantics.env.runID = "parallel";
	setDraft(draftView({ flowSelection: { disabled: ["gate"] }, qaModes: ["blackbox"] }, ["gate", "qa-whitebox"]));
	const g = panelSemantics.buildGraph();
	const edge = (a, b) => g.edges.some(e => e.a === a && e.b === b);
	check("independent batches both leave readiness", edge("n-start-readiness", "n-dev-left") && edge("n-start-readiness", "n-dev-right"));
	check("independent batch gates both feed final verification", edge("n-gate-left", "v-gate") && edge("n-gate-right", "v-gate"));
	check("independent batches are not serialized by the diagram", !edge("n-gate-left", "n-dev-right") && !edge("n-gate-right", "n-dev-left"));
	check("disabled and spike gate projection stays explicit", g.nodes.find(n => n.key === "n-gate-left").gateStatus === "DISABLED" && g.nodes.find(n => n.key === "n-gate-right").gateStatus === "NOT_APPLICABLE");
	for (const [status, label] of Object.entries({ DISABLED: "未启用", NOT_APPLICABLE: "不适用", QUEUED: "待验证", RUNNING: "运行中", PASS: "已通过", FAIL: "未通过" })) {
		eq("batch gate status " + status, panelSemantics.nodeStatusText("gate", status), label);
	}
	panelSemantics.env.runID = "";
	panelSemantics.env.state = { runs: [] };
}

// --- run labels: requirement name + time + status, full id only on tooltips ---
{
	eq("short id strips run- prefix and truncates", [panelSemantics.shortRunId("run-20261019-abcdef123456"), panelSemantics.shortRunId("panel-run-2"), panelSemantics.shortRunId("")], ["20261019-abc", "panel-run-2", "?"]);
	const r = { runId: "run-20261019-abcdef123456", status: "RUNNING", startedAt: "2026-10-19T14:32:05Z", requirement: "requirements.md" };
	check("label leads with the requirement name and keeps status", panelSemantics.runLabel(r).startsWith("requirements.md ·") && panelSemantics.runLabel(r).endsWith("RUNNING"));
	check("opaque id fragment stays out of the label", !/abcdef/.test(panelSemantics.runLabel(r)));
	check("label shows local time", /·\s*1?0-19\s+\d{2}:\d{2}\s*·/.test(panelSemantics.runLabel(r)));
	check("terminal status reads as ended", panelSemantics.runLabel({ runId: "x1", status: "COMPLETE", requirement: "requirements.md" }).endsWith("已结束"));
	check("run without a requirement falls back to short id", panelSemantics.runLabel({ runId: "run-x1", status: "RUNNING" }) === "run x1 · RUNNING");
	check("missing start time just omits the when", panelSemantics.runLabel({ runId: "x1", status: "RUNNING", requirement: "requirements.md" }) === "requirements.md · RUNNING");
	panelSemantics.env.state = { runs: [{ runId: "run-abc123", status: "COMPLETE", requirement: "requirements.md" }] };
	check("runRef resolves listed run", panelSemantics.runRef("run-abc123") === "requirements.md · 已结束");
	check("runRef falls back to short id", panelSemantics.runRef("gone") === "run gone");
}
// --- （当前） tracks the run-bound config in run mode, the pointer otherwise ---
{
	panelSemantics.env.state = { active: "默认", runs: [{ runId: "r1", status: "RUNNING", configuration: "工作" }] };
	panelSemantics.env.runID = "r1";
	check("run mode: current is the bound config", panelSemantics.currentName() === "工作");
	panelSemantics.env.runID = "";
	check("library mode: current is the active pointer", panelSemantics.currentName() === "默认");
	panelSemantics.env.runID = null;
}

// --- backend option errors show a translated reason; raw text stays on the tooltip ---
{
	const raw = "RuntimeBlocked: UNSUPPORTED_NATIVE_HOST: devin; execution adapters: [dsh zcode]";
	eq("RuntimeBlocked wrapper strips, host code translates", panelSemantics.optionsErrorText(raw), "该平台不支持原生执行通道");
	eq("UNREGISTERED_INSTALL translates", panelSemantics.optionsErrorText("UNREGISTERED_INSTALL: run root does not match its admitted root"), "运行时未登记安装");
	eq("unavailable suffix translates", panelSemantics.optionsErrorText("ZCODE_UNAVAILABLE: node or app-server script missing"), "平台可执行文件或脚本不可用");
	eq("capability suffix translates", panelSemantics.optionsErrorText("RuntimeBlocked: DEVIN_CAPABILITY: ACP protocol version 1 required"), "平台能力不满足适配要求");
	eq("binding suffix translates", panelSemantics.optionsErrorText("ZCODE_BINDING: missing or changed identity"), "会话绑定校验失败");
	eq("config suffix translates", panelSemantics.optionsErrorText("DSH_CONFIG: model selection was not applied"), "平台配置未生效");
	eq("protocol suffix translates", panelSemantics.optionsErrorText("CURSOR_PROTOCOL: handshake refused"), "平台协议不匹配");
	eq("unlisted code falls back", panelSemantics.optionsErrorText("DSH_TRANSPORT: native ACP process closed its output"), "平台选项查询失败");
	eq("plain message falls back", panelSemantics.optionsErrorText("dial tcp: connection refused"), "平台选项查询失败");
	const msg = panelSemantics.optionsErrorEl(raw);
	eq("first line carries the translated reason", msg.children[0].textContent, "暂取不到平台选项：该平台不支持原生执行通道");
	eq("platform reason is visible verbatim", msg.children[1].textContent, raw);
	eq("manual-entry hint kept", msg.children[2].textContent, "可手工填写平台/模型/强度（原生值）。");
	check("raw error text stays on the tooltip", msg.title === raw);
}

// --- effort labels prefer execution defaults and native configuration ---
{
	const answer = {
		inherited: { provider: "p", reasoningEffort: "formal-effort" },
		catalogue: { models: [{ value: "m", efforts: ["low", "high"], defaultEffort: "low" }, { value: "other", efforts: ["low", "high"], defaultEffort: "low" }], default: { model: "m", effort: "high" } },
	};
	const buttons = (options, ex) => {
		const row = document.createElement("div");
		panelSemantics.fillEfforts(row, options, ex, false);
		return row.children;
	};
	eq("formal execution effort precedes native configuration", buttons(answer, {})[0].textContent, "跟随默认（formal-effort）");
	const native = { ...answer, inherited: { provider: "p" } };
	const following = buttons(native, {});
	eq("native configured high precedes recommended low", following[0].textContent, "跟随默认（high）");
	check("following defaults highlights only the empty choice", following[0].className === "on" && !following[2].className);
	eq("changing model keeps native configured effort", buttons(native, { model: "other" })[0].textContent, "跟随默认（high）");
	const explicit = buttons(native, { reasoningEffort: "low" });
	check("explicit effort remains selected ahead of the follow choice", !explicit[0].className && explicit[1].className === "on");
	const otherPlatform = { ...answer, inherited: { provider: "other-platform" }, catalogue: { ...answer.catalogue, default: { model: "m", effort: "other-high" } } };
	eq("another platform clears formal effort and uses its own native default", buttons(otherPlatform, { provider: "other-platform" })[0].textContent, "跟随默认（other-high）");
	const recommended = { ...native, catalogue: { ...native.catalogue, default: { model: "m" } } };
	eq("model recommendation fills an unreported native effort", buttons(recommended, {})[0].textContent, "跟随默认（low）");
	eq("unreported native facts keep the default unspecified", buttons({ effective: {}, catalogue: { models: [] } }, {})[0].textContent, "跟随默认");
}

// --- idle run projections leave selection labels to the current draft ---
{
	const node = { node: "repair", enabled: false, editable: true };
	panelSemantics.env.state = { runs: [{ runId: "labels", configuration: "labels", status: "RUNNING", nodes: [node] }] };
	panelSemantics.env.editing = "labels";
	panelSemantics.env.runID = "labels";
	panelSemantics.env.work = {};
	eq("idle disabled projection supplies no runtime label", panelSemantics.nodeStatusText("repair"), "");
	check("bound idle draft starts selected", panelSemantics.nodeEnabled("repair"));
	setDraft(await editNode(panelSemantics.env.work, "repair", false));
	check("bound idle draft can be unselected", !panelSemantics.nodeEnabled("repair") && panelSemantics.nodeStatusText("repair") === "");
	setDraft(await editNode(panelSemantics.env.work, "repair", true));
	check("bound idle draft can be selected again", panelSemantics.nodeEnabled("repair") && panelSemantics.nodeStatusText("repair") === "");
	for (const [flag, label] of [["running", "运行中"], ["closing", "关闭中"], ["completed", "已完成"], ["bypassed", "已越过"]]) {
		node[flag] = true;
		eq("runtime " + flag + " retains its label", panelSemantics.nodeStatusText("repair"), label);
		delete node[flag];
	}
	panelSemantics.env.runID = "";
}

 fin();
 return;
}

if (params.get("probe") === "boundidentity") {
 await must(() => !!editing && !!work && nodeByResp("qa-blackbox"), "bound configuration loaded");
 const original = editing;
 for (const resp of ["qa-blackbox", "qa-whitebox"]) {
  click(nodeByResp(resp));
  click(await until(() => q('.inspector button.tg[data-f="enabled"]')));
 }
 await finishNodeEdits();
 ok("matching draft keeps the original configuration name", editing === original && dirtyShown());
 if (editing !== original || !dirtyShown()) {
	fin();
	return;
 }
 await save(editingScope, original, true);
 ok("save replaces the original configuration", editing === original && !dirtyShown() && option(original).configuration.qaModes.length === 2);
 fin();
 return;
}

if (params.get("probe") === "configidentity") {
	await must(() => q("#cfgTitle").textContent === "默认", "builtin default loaded");
	// Draft node edits only project the unsaved draft; requests records writes.
	const requests = [], realFetch = window.fetch.bind(window);
	window.fetch = (url, init) => {
		const body = url === "/api/configurations" && init?.method === "POST" ? JSON.parse(init.body) : null;
		if (body && body.operation !== "draft-node") {
			requests.push(body);
		}
		return realFetch(url, init);
	};
	const toggle = async resp => {
		click(nodeByResp(resp));
		click(await until(() => q('.inspector button.tg[data-f="enabled"]')));
		await finishNodeEdits();
	};
	await toggle("qa-blackbox");
	ok("partial route remains unsaved", dirtyShown());
	await toggle("qa-whitebox");
	ok("matching every node identifies full route without a write", editing === "全量路线" && !dirtyShown() && requests.length === 0);
	ok("recognition keeps activation and run selection unchanged", (await state()).active === "默认" && (await state()).runs.length === 0);
	await toggle("repair");
	ok("one node difference restores unsaved status", dirtyShown());
	click(q("#save"));
	await until(() => q("#saveBar .savebar"));
	const targets = q('#saveBar select[aria-label="保存到已有配置"]');
	ok("both builtins remain available as overwrite targets", [...targets.options].some(o => /默认（内置）/.test(o.textContent)) && [...targets.options].some(o => /全量路线（内置）/.test(o.textContent)) && !row("默认").classList.contains("skip"));
	if (![...targets.options].some(o => /默认（内置）/.test(o.textContent))) {
		fin();
		return;
	}
	setVal(targets, JSON.stringify(["project", "默认"]));
	fire(targets, "change");
	click(btn(q("#saveBar .save-existing"), "保存"));
	const cancelled = await until(() => q(".dlg"));
	ok("builtin overwrite preserves named confirmation", cancelled && cancelled.textContent.includes("默认"));
	click(btn(cancelled, "取消"));
	ok("cancelled overwrite preserves draft without HTTP mutation", editing === "全量路线" && dirtyShown() && requests.length === 0);
	click(btn(q("#saveBar .save-existing"), "保存"));
	click(btn(await until(() => q(".dlg")), "覆盖"));
	await must(() => editing === "默认" && !dirtyShown(), "builtin overwrite completes through actual HTTP API");
	const saved = requests.find(r => r.operation === "save");
	ok("builtin save carries project override and full node selection", saved && saved.scope === "project" && saved.name === "默认" && saved.overwrite && saved.candidate.qaModes.includes("blackbox") && saved.candidate.qaModes.includes("whitebox") && saved.candidate.flowSelection.disabled.includes("repair"));
	ok("overridden builtin shows its real scope and keeps reserved-name actions unavailable", /项目层/.test(row("默认").textContent) && !btn(row("默认"), "重命名") && !btn(row("默认"), "删除"));
	await toggle("repair");
	ok("returning to complete route identifies existing builtin again", editing === "全量路线" && !dirtyShown());
	await toggle("repair");
	ok("returning to overridden builtin identifies stored values", editing === "默认" && !dirtyShown());
	click(nodeByResp("product-review"));
	const rounds = await until(() => q('.inspector input[type="number"]'));
	setVal(rounds, "5");
	fire(rounds, "change");
	ok("round change identifies matching saved configuration", editing === "审查五轮" && !dirtyShown());
	ok("recognition and edits make only the explicit save request", requests.length === 1 && (await state()).active === "默认" && (await state()).runs.length === 0);
	const differentRounds = await until(() => q('.inspector input[type="number"]'));
	setVal(differentRounds, "4");
	fire(differentRounds, "change");
	click(q("#save"));
	await until(() => q("#saveBar .savebar"));
	setVal(q('#saveBar select[aria-label="新配置保存位置"]'), "user");
	const projectTarget = q('#saveBar select[aria-label="保存到已有配置"]');
	setVal(projectTarget, JSON.stringify(["project", "默认"]));
	fire(projectTarget, "change");
	click(btn(q("#saveBar .save-existing"), "保存"));
	click(btn(await until(() => q(".dlg")), "覆盖"));
	await must(() => editing === "默认" && !dirtyShown(), "overridden builtin can be saved repeatedly");
	ok("existing builtin override retains its actual scope despite new-save scope choice", requests.length === 2 && requests[1].scope === "project" && requests[1].candidate.roundLimits["product-review"] === 4 && (await state()).configurations.find(o => o.name === "默认").scope === "project");
	fin();
	return;
}

if (params.get("probe") === "savetarget") {
	await must(() => q("#cfgTitle").textContent === "工作", "source configuration loaded");
	click(nodeByResp("repair"));
	click(await until(() => q('.inspector button.tg[data-f="enabled"]')));
	await must(() => dirtyShown(), "source draft changed");
	const draft = JSON.stringify(work);
	click(q("#save"));
	await until(() => q("#saveBar .savebar"));
	const target = q('#saveBar select[aria-label="保存到已有配置"]');
	ok("existing save target dropdown is available", !!target);
	if (!target) {
		fin();
		return;
	}
	const targetSelect = () => q('#saveBar select[aria-label="保存到已有配置"]');
	const saveExisting = () => btn(q("#saveBar .save-existing"), "保存");
	const initialState = await state();
	const source = initialState.configurations.find(o => o.name === "工作").configuration;
	const requests = [], realFetch = window.fetch.bind(window);
	window.fetch = (url, init) => {
		if (url === "/api/configurations" && init?.method === "POST") {
			requests.push(JSON.parse(init.body));
		}
		return realFetch(url, init);
	};
	ok("target list includes both builtins and writable configuration scopes", target.options.length === 5 && [...target.options].slice(1).every(o => /默认（内置）|全量路线（内置）|工作（项目层）|用户配置（用户层）/.test(o.textContent)));
	ok("unselected target cannot save", saveExisting().disabled);
	const userTarget = JSON.stringify(["user", "用户配置"]);
	setVal(target, userTarget);
	fire(target, "change");
	target.focus();
	await poll();
	ok("focused target survives refresh without closing native selection", targetSelect() === target && document.activeElement === target && target.value === userTarget);
	const nameInput = q("#saveBar input[type=text]");
	setVal(nameInput, "独立的新名称");
	setVal(q('#saveBar select[aria-label="新配置保存位置"]'), "user");
	nameInput.focus();
	await poll();
	ok("focused new configuration name survives refresh", q("#saveBar input[type=text]") === nameInput && document.activeElement === nameInput && nameInput.value === "独立的新名称");
	nameInput.blur();
	await poll();
	ok("refresh preserves both independent save inputs and target", q("#saveBar input[type=text]").value === "独立的新名称" && q('#saveBar select[aria-label="新配置保存位置"]').value === "user" && targetSelect().value === userTarget);
	ok("selecting target neither switches source nor changes draft", editing === "工作" && JSON.stringify(work) === draft && dirtyShown() && requests.length === 0);
	await must(() => q("#drawer").getBoundingClientRect().left >= -1, "save drawer opening animation completes");
	for (const control of [targetSelect(), saveExisting(), q("#saveBar input[type=text]"), btn(q("#saveBar"), "存为新配置")]) {
		insideViewport(control, control.getAttribute("aria-label") || control.textContent);
	}
	click(saveExisting());
	const cancelDialog = await until(() => q(".dlg"));
	ok("dropdown overwrite uses original confirmation naming target", !!cancelDialog && /用户配置.*用户层/.test(cancelDialog.textContent));
	click(btn(cancelDialog, "取消"));
	ok("cancel leaves original source draft and no save request", editing === "工作" && JSON.stringify(work) === draft && requests.length === 0);
	click(saveExisting());
	click(btn(await until(() => q(".dlg")), "覆盖"));
	await must(() => editing === "用户配置" && !dirtyShown(), "confirmed dropdown save completes");
	const savedRequest = requests.find(r => r.operation === "save");
	ok("actual save request carries selected scope identity revision and full draft", !!savedRequest && savedRequest.scope === "user" && savedRequest.name === "用户配置" && savedRequest.overwrite === true && !("runId" in savedRequest) && JSON.stringify(savedRequest.expected) === JSON.stringify(initialState.revisions) && JSON.stringify(savedRequest.candidate) === draft);
	const savedState = await state();
	ok("selected user configuration holds draft and original source is unchanged", savedState.configurations.find(o => o.name === "用户配置").configuration.flowSelection.disabled.includes("repair") && JSON.stringify(savedState.configurations.find(o => o.name === "工作").configuration) === JSON.stringify(source));
	click(nodeByResp("product-review"));
	const changedLimit = await until(() => q('.inspector input[type="number"]'));
	setVal(changedLimit, "4");
	fire(changedLimit, "change");
	click(q("#save"));
	await until(() => targetSelect());
	setVal(targetSelect(), JSON.stringify(["project", "工作"]));
	fire(targetSelect(), "change");
	const pendingDraft = JSON.stringify(work);
	const beforeDelete = await state();
	await api.post("/api/configurations", { root: BOOT.root, operation: "delete", scope: "project", name: "工作", expected: beforeDelete.revisions });
	await poll();
	ok("removed target remains unavailable without selecting a different configuration", targetSelect().value === JSON.stringify(["project", "工作"]) && targetSelect().selectedOptions[0].disabled && saveExisting().disabled);
	click(saveExisting());
	ok("missing target cannot save or replace the draft", requests.filter(r => r.operation === "save").length === 1 && editing === "用户配置" && JSON.stringify(work) === pendingDraft);
	fin();
	return;
}

if (params.get("probe") === "bounds") {
	// Settle until the element's rect stops changing, so slide/fade transitions
	// cannot produce mid-animation bounds.
	const settle = async (elm, tries) => {
		let prev = null;
		for (let i = 0; i < (tries || 60); i++) {
			const r = elm.getBoundingClientRect();
			const s = [r.left, r.top, r.right, r.bottom].join(",");
			if (s === prev) {
				return r;
			}
			prev = s;
			await sleep(120);
		}
		return elm.getBoundingClientRect();
	};
	const inside = async (elm, name) => {
		if (!elm) {
			ok(name + " present", false);
			return;
		}
		const r = await settle(elm);
		ok(name + " fully inside viewport (L" + Math.round(r.left) + " T" + Math.round(r.top) + " R" + Math.round(r.right) + " B" + Math.round(r.bottom) + ")",
			r.left >= -1 && r.top >= -1 && r.right <= window.innerWidth + 1 && r.bottom <= window.innerHeight + 1);
	};
	await until(() => document.querySelectorAll(".node").length >= 1);
	const wantW = parseInt(params.get("wantW") || "390"), wantH = parseInt(params.get("wantH") || "844");
	ok("viewport is exactly " + wantW + "x" + wantH + " css px (got " + window.innerWidth + "x" + window.innerHeight + ")", window.innerWidth === wantW && window.innerHeight === wantH);
	ok("no horizontal overflow (scrollWidth=" + document.documentElement.scrollWidth + ")", document.documentElement.scrollWidth <= window.innerWidth + 1);
	const boxes = [...document.querySelectorAll(".node")].map(n => ({ x: parseFloat(n.style.left), y: parseFloat(n.style.top), w: n.offsetWidth, h: n.offsetHeight }));
	ok("graph cards do not overlap at narrow viewport", boxes.every((a, i) => boxes.slice(i + 1).every(b => a.x + a.w <= b.x || b.x + b.w <= a.x || a.y + a.h <= b.y || b.y + b.h <= a.y)));
	const footerButtons = [...document.querySelectorAll(".footer button")].filter(b => b.getClientRects().length > 0);
	ok("primary footer action is visible", footerButtons.length > 0 && footerButtons.includes(q("#apply")));
	if (BOOT.mode !== "intake" && selectedRun()) {
		ok("run footer hides standalone save and keeps one apply action", q("#save").getClientRects().length === 0 && footerButtons.length === 1);
	}
	else {
		ok("library and intake expose save and apply", footerButtons.includes(q("#save")) && footerButtons.length === 2);
	}
	for (const b of footerButtons) {
		await inside(b, "footer button " + b.textContent.trim().slice(0, 8));
	}
	await inside(q(".win"), ".win itself");
	await inside(q(".footer"), "footer");
	await inside(q("#winClose"), "window close button");
	await inside(q("#runSel"), "run selector");
	const dr = q(".drawer");
	ok("drawer open at measure time", !!(dr && dr.classList.contains("open")));
	await inside(dr, "drawer " + (dr && dr.className));
	// Close the drawer: its scrim legitimately owns clicks while open.
	click(q("#scrim"));
	await until(() => !q(".drawer.open"), 60);
	// In-viewport is not enough: buttons must be clickable through their
	// clipping ancestors too.
	for (const b of footerButtons) {
		await inside(b, "footer button after drawer closes " + b.textContent.trim().slice(0, 8));
		const r = b.getBoundingClientRect();
		const tag = b.textContent.trim().slice(0, 8);
		// Edge midpoints avoid border-radius corners while still covering
		// every side of the painted area.
		const pts = [["center", r.left + r.width / 2, r.top + r.height / 2],
			["top", r.left + r.width / 2, r.top + 1], ["bottom", r.left + r.width / 2, r.bottom - 1],
			["left", r.left + 1, r.top + r.height / 2], ["right", r.right - 1, r.top + r.height / 2]];
		for (const [where, x, y] of pts) {
			const hit = document.elementFromPoint(x, y);
			const label = hit ? (hit.id || hit.className || hit.tagName) : "null";
			ok("footer button " + tag + " hit@" + where + " (" + String(label).slice(0, 30) + ", rect " + [r.left, r.top, r.right, r.bottom].map(Math.round).join(",") + ")",
				hit === b || (hit && b.contains(hit)) || (hit && hit.closest && hit.closest("button") === b));
		}
	}
	click(nodeByResp("gate"));
	await until(() => q(".inspector input"), 60);
	await inside(q(".inspector"), "inspector open " + (q(".inspector") && q(".inspector").className));
	fin();
	return;
}

if (params.get("probe") === "badjson") {
	step = "badjson error banner";
	const b = await until(() => q(".banner.show"), 300);
	ok("invalid config shows real error", !!(b && /读取失败|json|JSON|invalid|格式/i.test(b.textContent)));
	await ready(); // the test restores valid bytes now
	step = "in-place recovery";
	const t = await untilReal(() => {
		const e = q("#cfgTitle");
		return e && e.textContent === "修复后" ? e : null;
	}, 900);
	ok("repaired config loads in place", !!t);
	ok("graph nodes render after recovery", document.querySelectorAll(".node").length >= 1);
	fin();
	return;
}

if (params.get("probe") === "revisions") {
	await until(() => document.querySelectorAll(".node").length >= 1);
	step = "dirty draft before external edit";
	click(nodeByResp("repair"));
	click(await until(() => q(".inspector .tg")));
	ok("draft dirty before external edit", (await until(() => dirtyShown())) !== null);
	await ready(); // the test performs a legitimate external settings edit now
	step = "conflict banner";
	const conflict = await untilReal(() => {
		const b = q(".banner.show");
		return b && /别处被修改/.test(b.textContent) ? b : null;
	}, 900);
	ok("external edit shows conflict banner naming a layer", !!conflict && /用户层|项目层/.test(conflict.textContent));
	const sExt = await state();
	ok("external value visible in state", !!(sExt.effective && sExt.effective.values && sExt.effective.values.capacity === 17));
	step = "stale flag edit rejected";
	const errText = () => ((q(".banner.show") || {}).textContent || "") + "|" + ((q("#msg") || {}).textContent || "");
	click(q("#setrow input[type=checkbox]"));
	const staleToast = await until(() => /changed since|已更改|修订|别处被修改/i.test(errText()) ? errText() : null, 120);
	ok("stale flag edit surfaces conflict", !!staleToast);
	const sSel = await state();
	ok("rejected flag edit left server value", !!(sSel.effective && sSel.effective.values && sSel.effective.values.panelSelection === true));
	await until(() => q("#setrow input[type=checkbox]") && q("#setrow input[type=checkbox]").checked === true, 60);
	ok("rejected checkbox reverted by re-render", !!(q("#setrow input[type=checkbox]") && q("#setrow input[type=checkbox]").checked === true));
	step = "stale config save rejected";
	click(q("#save"));
	await until(() => !!q("#saveBar .savebar"), 60);
	const targetName = q("#cfgTitle").textContent;
	const staleTarget = q('#saveBar select[aria-label="保存到已有配置"]');
	setVal(staleTarget, JSON.stringify([option(targetName).scope || "project", targetName]));
	fire(staleTarget, "change");
	click(btn(q("#saveBar .save-existing"), "保存"));
	const saveErr = await until(() => /changed since|已更改|修订|别处被修改/i.test(errText()) ? errText() : null, 180);
	ok("stale config save rejected", !!saveErr);
	ok("draft kept after rejected save", dirtyShown() && q("#cfgTitle").textContent === targetName);
	const sKeep = await state();
	const keepCfg = (sKeep.configurations || []).find(c => c.name === targetName);
	ok("stored bytes kept external edit", !!(keepCfg && !(keepCfg.configuration.flowSelection && (keepCfg.configuration.flowSelection.disabled || []).includes("repair"))));
	step = "explicit overwrite mine";
	click(btn(q(".banner.show"), "用我的覆盖"));
	ok("overwrite mine clears dirty", (await until(() => !dirtyShown(), 180)) !== null);
	const sDone = await state();
	const doneCfg = (sDone.configurations || []).find(c => c.name === targetName);
	ok("stored draft applied", !!(doneCfg && doneCfg.configuration.flowSelection && (doneCfg.configuration.flowSelection.disabled || []).includes("repair")));
	ok("external edit still present", !!(sDone.effective && sDone.effective.values && sDone.effective.values.capacity === 17));
	fin();
	return;
}

if (params.get("probe") === "runconflict") {
	await must(() => q("#runSel").value === "panel-run-2" && q("#cfgTitle").textContent === "备选", "requested run initially selected");
	const selector = q("#runSel");
	selector.value = "panel-run";
	fire(selector, "change");
	await must(() => /该 run 已在其他面板窗口打开/.test(document.body.textContent), "occupied run is rejected");
	ok("rejected switch restores selected run and configuration", selector.value === "panel-run-2" && q("#cfgTitle").textContent === "备选");
	fin();
	return;
}

if (params.get("probe") === "requestedrun") {
	await must(() => q("#runSel").value === "panel-run-2" && q("#cfgTitle").textContent === "备选", "requested run and its configuration are selected");
	ok("project root is shown", q("#projectRoot").textContent === BOOT.root);
	fin();
	return;
}

if (params.get("probe") === "runs") {
	await until(() => document.querySelectorAll(".node").length >= 1);
	const s0 = await state();
	const runs = (s0.runs || []).filter(r => r.status !== "COMPLETE" && r.status !== "ABORTED");
	ok("two live runs listed", runs.length === 2);
	if (runs.length !== 2) {
		fin();
		return;
	}
	const sel0 = q("#runSel");
	ok("run selector lists both runs", !!sel0 && sel0.options.length === 3);
	ok("run selector labels each run by its requirement", !!sel0 && [...sel0.options].every(o => o.value === "" || (/requirements\.md ·/.test(o.textContent) && o.title === o.value)));
	const shown = q("#cfgTitle").textContent;
	const bound = runs.find(r => r.configuration === shown);
	ok("initial view shows a bound config", !!bound);
	const other = runs.find(r => r !== bound);
	step = "run switch loads bound config";
	sel0.value = other.runId;
	fire(sel0, "change");
	ok("run switch loads bound config", (await until(() => q("#cfgTitle").textContent === other.configuration)) !== null);
	ok("run badge shows the requirement label, not the raw id", (await until(() => {
		const ri = q("#runinfo");
		return ri && /requirements\.md · \d{1,2}-\d{1,2} \d{2}:\d{2} · /.test(ri.textContent) && !ri.textContent.includes(other.runId) ? ri : null;
	})) !== null);
	ok("full run id kept in tooltip", !!(q("#runinfo [title]") && q("#runinfo [title]").title === other.runId));
	ok("selector option carries the requirement label", !!sel0 && [...sel0.options].some(o => o.value === other.runId && /requirements\.md ·/.test(o.textContent)));
	ok("（当前） badge marks the bound config in run mode", !!(row(other.configuration) && row(other.configuration).querySelector(".curmark")));
	ok("（当前） badge not left on the pointer target", !(row(bound.configuration) && row(bound.configuration).querySelector(".curmark")));
	ok("header badge follows the current config", q("#curBadge") && q("#curBadge").style.display !== "none" && q("#curBadge").textContent === "（当前）");
	step = "locked node read-only on bound config";
	const lockedNode = (other.nodes || []).find(n => !n.editable);
	if (lockedNode) {
		click(nodeByResp(lockedNode.node));
		const tg = await until(() => q(".inspector .tg"), 60);
		ok("locked node control disabled", !!tg && tg.disabled === true);
		esc(); // close inspector
	} else {
		skip("locked node read-only on bound config");
	}
	step = "disabled node keeps a usable enable switch";
	click(nodeByResp("qa-blackbox"));
	const tgOff = await until(() => q(".inspector .tg"), 60);
	ok("disabled node keeps a usable enable switch", !!tgOff && tgOff.disabled === false);
	ok("disabled node not reported as ended", !/已经结束/.test((q("#insp") || {}).textContent || ""));
	esc();
	await until(() => !q(".inspector.open"), 60);
	step = "dirty run switch guarded";
	click(nodeByResp("qa-blackbox"));
	click(await until(() => q(".inspector.open .tg"), 60));
	ok("edit marks dirty", (await until(() => dirtyShown())) !== null);
	const sel1 = q("#runSel");
	sel1.value = bound.runId;
	fire(sel1, "change");
	const dlg = await until(() => q(".dlg"), 60);
	ok("dirty run switch guarded", !!(dlg && btn(dlg, "取消") && btn(dlg, "放弃修改")));
	click(btn(dlg, "取消"));
	await until(() => !q(".dlg"), 60);
	ok("cancel keeps draft and run", dirtyShown() && q("#cfgTitle").textContent === other.configuration && q("#runSel").value === other.runId);
	step = "discard switches bound config";
	const sel2 = q("#runSel");
	sel2.value = bound.runId;
	fire(sel2, "change");
	const dlg2 = await until(() => q(".dlg"), 60);
	click(btn(dlg2, "放弃修改"));
	ok("discard switches to other bound config", (await until(() => q("#cfgTitle").textContent === bound.configuration && !dirtyShown())) !== null);
	fin();
	return;
}

if (params.get("probe") === "savecancel") {
	await until(() => document.querySelectorAll(".node").length >= 1);
	for (const variant of ["esc", "scrim"]) {
		step = variant + " cancels pending continuation";
		click(nodeByResp("product-review"));
		const rounds = await until(() => q('.inspector.open input[type="number"]'));
		setVal(rounds, String(Number(rounds.value) + 1));
		fire(rounds, "change");
		await must(() => dirtyShown(), variant + ": real unsaved draft prepared");
		const home = q("#cfgTitle").textContent;
		const away = home === "默认" ? "工作" : "默认";
		if (!q(".drawer.open")) {
			click(q("#libBtn"));
		}
		click(row(away));
		const dlg = await until(() => q(".dlg"), 60);
		click(btn(dlg, "保存"));
		await until(() => !!q("#saveBar .savebar"), 90);
		if (variant === "esc") {
			esc();
		}
		else {
			click(q("#scrim"));
		}
		await until(() => !q(".drawer.open"), 60);
		// An unrelated save of the same draft must not run the cancelled
		// continuation (switching to the other configuration).
		click(q("#save"));
		await until(() => !!q("#saveBar .savebar"), 60);
		click(row(home));
		await until(() => !dirtyShown(), 180);
		ok(variant + ": cancelled continuation did not fire", q("#cfgTitle").textContent === home);
	}
	fin();
	return;
}

if (params.get("probe") === "gates") {
	await until(() => nodeByResp("gate"));
	click(nodeByResp("gate"));
	await until(() => q('.inspector input[data-f="gates:all"]'), 120);
	const all = () => q('.inspector input[data-f="gates:all"]');
	const items = () => [...document.querySelectorAll('.inspector input[data-f^="gate:"]')];
	const gates = ["complexity-gate", "implementation-quality-gate"];
	const before = JSON.stringify(work);
	ok("all gates label contains no future wording", all().parentElement.textContent.trim() === "全部门" && !q("#insp").textContent.includes("将来新增"));
	if (params.get("directory") !== "available") {
		ok("unavailable or empty directory cannot claim all selected", all().disabled && !all().checked && !all().indeterminate && items().length === 0);
		ok("directory failure preserves saved selections", JSON.stringify(work) === before && work.gates[0] === "unreported-gate");
		fin();
		return;
	}
	ok("implicit all shows every ordinary gate checked", items().length === gates.length && all().checked && items().every(c => c.checked));
	if (items().length !== gates.length) {
		fin();
		return;
	}
	const summary = q(".gate-summary"), options = q(".gate-options"), descriptions = [...document.querySelectorAll(".gate-description")];
	const firstEntry = items()[0].closest(".gate-option"), nextEntry = items()[1].closest(".gate-option");
	ok("all gates is a separate summary above indented entries", !!summary && !!options && summary.parentElement === options.parentElement && !summary.closest(".gate-options") && options.getBoundingClientRect().left > summary.getBoundingClientRect().left);
	ok("summary has a distinct card surface", getComputedStyle(summary).backgroundColor !== getComputedStyle(firstEntry).backgroundColor && getComputedStyle(summary).borderTopStyle === "solid");
	const description = firstEntry.querySelector(".gate-description");
	const expectedDescription = "检查职责与复杂度。\nCheck ownership and boundaries.\n" + "UnbrokenGateDescription".repeat(12) + "\n<em>保持文本</em>";
	ok("gate description preserves exact multiline metadata as plain text", descriptions.length === 1 && description.textContent === expectedDescription && !description.querySelector("em"));
	ok("gate without a description has no placeholder", !nextEntry.querySelector(".gate-description") && nextEntry.textContent === gates[1]);
	const descRect = description.getBoundingClientRect(), nextRect = nextEntry.getBoundingClientRect(), copyRect = firstEntry.querySelector(".gate-copy").getBoundingClientRect();
	ok("long multiline description wraps within its own gate entry", getComputedStyle(description).whiteSpace === "pre-wrap" && getComputedStyle(description).overflowWrap === "anywhere" && description.scrollWidth <= description.clientWidth + 1 && descRect.right <= copyRect.right + 1 && descRect.bottom <= nextRect.top + 1);
	if (params.get("layout") === "1") {
		closeDrawer();
		await until(() => !q(".drawer.open"), 60);
		const picker = q(".gate-picker");
		if (picker) {
			picker.scrollIntoView({ block: "start" });
		}
		await until(() => picker && picker.getBoundingClientRect().height > 0, 60);
		fin();
		return;
	}
	step = "shared quality gate options";
	const gateKeys = [...document.querySelectorAll('.node[data-resp="gate"]')].map(n => n.dataset.key);
	const initialExecution = structuredClone(execOf(work, "gate"));
	const gateProvider = await must(() => q('.inspector select[data-f="provider"]'), "shared gate execution controls loaded", 240);
	gateProvider.value = "zcode";
	fire(gateProvider, "change");
	const gateModel = await must(() => {
		const s = q('.inspector select[data-f="model"]');
		return s && [...s.options].some(o => o.value === "model-B2") ? s : null;
	}, "shared gate platform models loaded", 240);
	gateModel.value = "model-B2";
	fire(gateModel, "change");
	const gateEffort = await must(() => q('.inspector .efforts button[data-e="b2-high"]'), "shared gate effort loaded", 240);
	click(gateEffort);
	click(items()[0]);
	for (const key of gateKeys) {
		click(q('.node[data-key="' + key + '"]'));
		await must(() => q('.inspector select[data-f="model"]'), "gate inspector remains available at " + key);
		ok("gate choices are shared at " + key, !items()[0].checked && items()[1].checked && all().indeterminate);
		ok("execution choices are shared at " + key, q('.inspector select[data-f="provider"]').value === "zcode" && q('.inspector select[data-f="model"]').value === "model-B2" && q('.inspector .efforts button[data-e="b2-high"]').classList.contains("on"));
		ok("gate cards share execution chips at " + key, [...document.querySelectorAll('.node[data-resp="gate"]')].every(n => /zcode/.test(n.textContent) && /model-B2/.test(n.textContent) && /b2-high/.test(n.textContent)));
	}
	click(q('.inspector button[data-f="enabled"]'));
	await must(() => [...document.querySelectorAll('.node[data-resp="gate"]')].every(n => n.classList.contains("disabled")), "every quality gate closes through the same responsibility");
	click(q('.node[data-key="' + gateKeys[0] + '"]'));
	click(await must(() => q('.inspector button[data-f="enabled"]'), "shared gate toggle restored"));
	await must(() => all() && items().length === gates.length, "shared gate choices restored");
	await must(() => [...document.querySelectorAll('.node[data-resp="gate"]')].every(n => !n.classList.contains("disabled")), "every quality gate reopens through the same responsibility");
	const enabledControl = q('.inspector button[data-f="enabled"]'), enabledChoices = items();
	const metadataReads = () => performance.getEntriesByType("resource").filter(r => ["/api/gates", "/api/execution-options"].includes(new URL(r.name).pathname)).length;
	const readsBeforeEnable = metadataReads();
	click(enabledControl);
	await must(() => !nodeEnabled("gate") && q("#insp").textContent.includes("质量门节点已关闭：普通门、分片门、合并门均不派发。"), "disabled gate information describes its current draft");
	click(enabledControl);
	await must(() => nodeEnabled("gate") && !q("#insp").textContent.includes("质量门节点已关闭"), "reenabling gates removes their disabled information");
	ok("enabled information updates retain controls without metadata reads", q('.inspector button[data-f="enabled"]') === enabledControl && items().every((c, index) => c === enabledChoices[index]) && metadataReads() === readsBeforeEnable);
	click(items()[0]);
	setExec(work, "gate", initialExecution);
	change();
	await renderInspector(true);
	await must(() => all() && items().length === gates.length, "original gate execution restored");
	const originalAll = all(), originalItems = items(), provider = q('.inspector select[data-f="provider"]');
	const queries = path => performance.getEntriesByType("resource").filter(r => new URL(r.name).pathname === path).length;
	const gateQueries = queries("/api/gates"), optionQueries = queries("/api/execution-options");
	click(items()[0]);
	ok("deselecting implicit all preserves remaining gates", JSON.stringify(work.gates) === JSON.stringify([gates[1]]) && !all().checked && all().indeterminate && !items()[0].checked && items()[1].checked);
	click(items()[0]);
	ok("selecting each gate makes all checked", all().checked && !all().indeterminate && work.gates.length === 2);
	click(all());
	ok("all can clear every gate", Array.isArray(work.gates) && work.gates.length === 0 && !all().checked && !all().indeterminate && items().every(c => !c.checked));
	click(all());
	ok("all can select every gate using omitted protocol value", gatesAll(work) && all().checked && items().every(c => c.checked));
	ok("gate toggles retain controls and make no metadata requests", all() === originalAll && items().every((c, i) => c === originalItems[i]) && q('.inspector select[data-f="provider"]') === provider && queries("/api/gates") === gateQueries && queries("/api/execution-options") === optionQueries);
	work.gates = [...gates, "unreported-gate"];
	await renderInspector(true);
	ok("explicit full list also checks all", all().checked && !all().indeterminate && items().every(c => c.checked));
	click(items()[0]);
	ok("individual edits preserve unreported saved gates", work.gates.includes("unreported-gate") && work.gates.includes(gates[1]) && !work.gates.includes(gates[0]) && all().indeterminate);
	const saveGates = async () => {
		click(q("#save"));
		await until(() => q("#saveBar .savebar"));
		click(row("门配置"));
		if (q(".dlg")) {
			click(btn(q(".dlg"), "覆盖"));
		}
		await must(() => !dirtyShown() && all() && !all().disabled && items().length === gates.length, "save restores gate selection controls", 180);
		return (await state()).configurations.find(c => c.name === "门配置").configuration;
	};
	let stored = await saveGates();
	ok("save persists the actual selected gate contents", JSON.stringify(stored.gates) === JSON.stringify([gates[1], "unreported-gate"]));
	click(row("默认"));
	await until(() => q("#cfgTitle").textContent === "默认");
	click(row("门配置"));
	await until(() => q("#cfgTitle").textContent === "门配置");
	click(nodeByResp("gate"));
	await until(() => items().length === 2);
	ok("reopening restores partial selection and unreported value", all().indeterminate && !items()[0].checked && items()[1].checked && work.gates.includes("unreported-gate"));
	click(all());
	click(all());
	stored = await saveGates();
	ok("save persists explicit empty selection", Array.isArray(stored.gates) && stored.gates.length === 0);
	click(all());
	stored = await saveGates();
	ok("save preserves omitted all selection semantics", stored.gates === undefined || stored.gates === null);
	click(nodeByResp("repair"));
	click(nodeByResp("gate"));
	await until(() => items().length === 2);
	ok("reopening implicit all still lists every gate", all().checked && items().every(c => c.checked));
	const projected = await loadState(), previousRuns = projected.runs, previousRunID = runID;
	projected.runs = [{ runId: "gate-lock", status: "RUNNING", configuration: editing, nodes: [{ node: "gate", enabled: true, editable: false }] }];
	runID = "gate-lock";
	await renderInspector(true);
	await must(() => all() && items().length === gates.length, "locked gate controls loaded");
	ok("locked gate selection disables all and individual controls", all().disabled && items().every(c => c.disabled));
	ok("locked configuration does not lock gate content editing", [...document.querySelectorAll(".gate-entry .gbtn")].length > 0 && [...document.querySelectorAll(".gate-entry .gbtn")].every(c => !c.disabled) && !q(".gnew").disabled);
	projected.runs = previousRuns;
	runID = previousRunID;
	render();
	step = "complete route uses the same configuration library as other routes";
	const libraryBefore = await state();
	ok("full route is a builtin list entry with standard copy and activation actions", !!row("全量路线") && /内置/.test(row("全量路线").textContent) && !!btn(row("全量路线"), "复制") && !!btn(row("全量路线"), "设为默认") && !btn(row("全量路线"), "删除") && !btn(row("全量路线"), "重命名") && ![...document.querySelectorAll(".header button")].some(b => b.textContent === "全量路线"));
	click(row("全量路线"));
	await until(() => q("#cfgTitle").textContent === "全量路线");
	ok("selecting the builtin full route loads all nodes QA and ordinary gates cleanly", RESP.every(n => nodeEnabled(n.id)) && gatesAll(work) && !dirtyShown() && editing === "全量路线");
	const libraryAfter = await state();
	ok("selecting full route does not activate or start a run", libraryAfter.active === libraryBefore.active && JSON.stringify(libraryAfter.runs) === JSON.stringify(libraryBefore.runs));
	click(nodeByResp("qa-blackbox"));
	const warning = await until(() => q(".inspector .warning"));
	ok("blackbox warning retains cost and platform advice and is shared with its node tooltip", !!warning && /工作量、耗时和 token 消耗可能较大/.test(warning.textContent) && warning.textContent.includes("建议搭配真实测试平台使用") && nodeByResp("qa-blackbox").title === warning.textContent);
	click(nodeByResp("qa-whitebox"));
	ok("whitebox does not inherit the blackbox warning", !q(".inspector .warning") && !nodeByResp("qa-whitebox").title);
	click(q("#save"));
	const fullName = await until(() => q("#saveBar input[type=text]"));
	setVal(fullName, "全量配置");
	fire(fullName, "change");
	click(btn(q("#saveBar"), "存为新配置"));
	await until(() => !dirtyShown() && q("#cfgTitle").textContent === "全量配置", 180);
	const savedRoute = (await state()).configurations.find(c => c.name === "全量配置").configuration;
	ok("save-as persists all nodes both QA modes and omitted gates", RESP.every(n => nodeEnabled(savedRoute, n.id)) && savedRoute.qaModes.includes("blackbox") && savedRoute.qaModes.includes("whitebox") && gatesAll(savedRoute));
	click(row("默认"));
	await until(() => q("#cfgTitle").textContent === "默认");
	click(row("全量配置"));
	await until(() => q("#cfgTitle").textContent === "全量配置");
	ok("reopening the saved complete route restores its selections", RESP.every(n => nodeEnabled(n.id)) && gatesAll(work));
	click(btn(row("全量路线"), "复制"));
	await until(() => q("#cfgTitle").textContent === "全量路线 副本" && !dirtyShown());
	const copiedRoute = (await state()).configurations.find(c => c.name === "全量路线 副本");
	ok("copy action preserves the actual builtin full selection", !!copiedRoute && RESP.every(n => nodeEnabled(copiedRoute.configuration, n.id)) && gatesAll(copiedRoute.configuration));
	click(btn(row("全量路线"), "设为默认"));
	await until(async () => (await state()).active === "全量路线");
	ok("builtin full route can be activated through the standard list action", (await state()).active === "全量路线");
	click(row("全量路线"));
	await until(() => q("#cfgTitle").textContent === "全量路线");
	click(q("#save"));
	await until(() => q("#saveBar .savebar"));
	ok("all builtin entries remain selectable overwrite targets", !row("默认").classList.contains("skip") && !row("全量路线").classList.contains("skip") && [...q('#saveBar select[aria-label="保存到已有配置"]').options].some(o => o.textContent === "默认（内置）"));
	esc();
	fin();
	return;
}

if (params.get("probe") === "qa") {
	await until(() => document.querySelectorAll(".node").length >= 1);
	step = "disabled qa anchors rendered";
	const bb = nodeByResp("qa-blackbox"), wb = nodeByResp("qa-whitebox");
	ok("disabled qa anchors still rendered", !!bb && !!wb);
	ok("disabled qa anchors carry disabled style", !!bb && bb.classList.contains("disabled") && !!wb && wb.classList.contains("disabled"));
	step = "enable blackbox from defaults";
	click(bb);
	const tg0 = await until(() => q(".inspector .tg"), 60);
	ok("blackbox inspector opens", !!tg0);
	click(tg0);
	ok("enabling blackbox marks dirty", (await until(() => dirtyShown())) !== null);
	step = "save as new keeps mapping";
	click(q("#save"));
	const nameInput = await until(() => q("#saveBar input[type=text]"), 60);
	setVal(nameInput, "qa测试");
	fire(nameInput, "change");
	click(btn(q("#saveBar"), "存为新配置"));
	await until(() => !dirtyShown(), 180);
	const s1 = await state();
	const c1 = (s1.configurations || []).find(c => c.name === "qa测试");
	ok("stored qaModes has blackbox only", !!(c1 && (c1.configuration.qaModes || []).length === 1 && c1.configuration.qaModes[0] === "blackbox"));
	step = "enable whitebox";
	click(nodeByResp("qa-whitebox"));
	click(await until(() => q(".inspector .tg"), 60));
	click(q("#save"));
	await until(() => !!q("#saveBar .savebar"), 60);
	click(row("qa测试"));
	if (q(".dlg")) {
		click(btn(q(".dlg"), "覆盖"));
	}
	await until(() => editing === "qa测试" && !dirtyShown(), 180);
	const s2 = await state();
	const c2 = (s2.configurations || []).find(c => c.name === "qa测试");
	ok("stored qaModes has both", !!(c2 && (c2.configuration.qaModes || []).includes("blackbox") && (c2.configuration.qaModes || []).includes("whitebox")));
	step = "disable both";
	click(nodeByResp("qa-blackbox"));
	click(await until(() => q(".inspector .tg"), 60));
	click(nodeByResp("qa-whitebox"));
	click(await until(() => q(".inspector .tg"), 60));
	click(q("#save"));
	await until(() => !!q("#saveBar .savebar"), 60);
	click(row("qa测试"));
	if (q(".dlg")) {
		click(btn(q(".dlg"), "覆盖"));
	}
	await until(() => editing === "qa测试" && !dirtyShown(), 180);
	const s3 = await state();
	const c3 = (s3.configurations || []).find(c => c.name === "qa测试");
	ok("stored qaModes empty, qa disabled", !!(c3 && !(c3.configuration.qaModes || []).length && c3.configuration.flowSelection && (c3.configuration.flowSelection.disabled || []).includes("qa")));
	fin();
	return;
}

if (params.get("probe") === "execsel") {
	await until(() => document.querySelectorAll(".node").length >= 1);
	step = "duplicate new name rejected";
	click(q("#newCfg"));
	let d = await until(() => q(".dlg"), 60);
	ok("new dialog opens", !!d);
	const inp = d && d.querySelector("input");
	setVal(inp, "工作");
	fire(inp, "change");
	click(btn(d, "创建"));
	const again = await until(() => q(".dlg"), 60);
	ok("duplicate name re-prompts instead of switching", !!again && again !== d);
	click(btn(again, "取消"));
	await until(() => !q(".dlg"), 60);
	ok("editing target unchanged after rejected name", q("#cfgTitle").textContent === "工作");
	ok("library has exactly one 工作 row", [...document.querySelectorAll(".cfg")].filter(r => {
		const n = r.querySelector(".n span");
		return n && n.textContent === "工作";
	}).length === 1);
	ok("no draft left by rejected name", !dirtyShown());
	step = "unsaved new config still gets dynamic selects";
	click(q("#newCfg"));
	d = await until(() => q(".dlg"), 60);
	const inp2 = d && d.querySelector("input");
	setVal(inp2, "未存配置");
	fire(inp2, "change");
	click(btn(d, "创建"));
	ok("new draft becomes editing target", (await until(() => q("#cfgTitle").textContent === "未存配置" && dirtyShown())) !== null);
	click(nodeByResp("repair"));
	ok("opening the first inspector starts its catalogue read", !!q(".inspector .lockmsg.load"));
	const selP0 = await until(() => q('.inspector select[data-f="provider"]'), 240);
	ok("unsaved draft renders dynamic provider select", !!selP0);
	ok("loading placeholder cleared once options land", !q(".inspector .lockmsg.load"));
	ok("provider select lists fixture platforms", !!selP0 && [...selP0.options].some(o => o.value === "zcode"));
	ok("unrecognized platform marked and disabled", !!selP0 && [...selP0.options].some(o => o.value === "devin" && o.disabled && /未识别/.test(o.textContent) && o.title === "未识别执行程序；请检查 PATH 或指定程序完整路径"));
	if (!selP0) {
		results.push("FAIL diag selP0-absent " + JSON.stringify({editing, sel, selKey, inspGen, inspSig, active: document.activeElement ? document.activeElement.outerHTML.slice(0, 500) : null, inspector: q("#insp") ? q("#insp").outerHTML.slice(0, 3000) : null, cacheKeys: Object.keys(optCache)}));
		renderResults();
		fin();
		return;
	}
	step = "shared default catalogue and selection tags";
	ok("enabled stage shows selected tag", nodeByResp("repair").querySelector(".st").textContent === "已选择");
	ok("disabled stage shows unselected tag", nodeByResp("qa-blackbox").querySelector(".st").textContent === "未选择");
	const selectedCard = nodeByResp("development"), unselectedCard = nodeByResp("qa-blackbox");
	const selectedStyle = getComputedStyle(selectedCard), unselectedStyle = getComputedStyle(unselectedCard);
	ok("selected cards have a bright solid border and glow", selectedStyle.borderTopStyle === "solid" && selectedStyle.boxShadow !== "none");
	ok("unselected cards use a separate dashed surface", unselectedStyle.borderTopStyle === "dashed" && unselectedStyle.backgroundColor !== selectedStyle.backgroundColor && unselectedStyle.boxShadow === "none");
	const selectedTag = getComputedStyle(selectedCard.querySelector(".st")), unselectedTag = getComputedStyle(unselectedCard.querySelector(".st"));
	ok("selection tags have distinct text and background colours", selectedTag.color !== unselectedTag.color && selectedTag.backgroundColor !== unselectedTag.backgroundColor);
	ok("legend distinguishes selection from current editing", q(".legend").textContent.includes("已选择") && q(".legend").textContent.includes("未选择") && q(".legend").textContent.includes("当前编辑"));
	const cacheCount = Object.keys(optCache).length;
	for (const resp of RESP) {
		click(nodeByResp(resp.id));
		await until(() => q('.inspector select[data-f="provider"]'), 60);
		ok("default catalogue renders immediately for " + resp.id, !q(".inspector .lockmsg.load"));
	}
	ok("all nodes share one default catalogue entry", Object.keys(optCache).length === cacheCount);
	click(nodeByResp("repair"));
	await until(() => q('.inspector select[data-f="provider"]'), 60);
	const inheritedProvider = q('.inspector select[data-f="provider"]');
	inheritedProvider.value = "codex";
	fire(inheritedProvider, "change");
	ok("explicit inherited platform keeps the cached catalogue visible", !q(".inspector .lockmsg.load") && !!q('.inspector select[data-f="model"]'));
	await new Promise(r => setTimeout(r, 0));
	inheritedProvider.value = "";
	fire(inheritedProvider, "change");
	await new Promise(r => setTimeout(r, 0));
	const defaultEffort = q('.inspector .efforts button[data-e=""]');
	ok("omitted effort selects follow default", !!defaultEffort && defaultEffort.classList.contains("on") && !execOf(work, "repair").reasoningEffort);
	ok("follow default shows configured effort ahead of the model recommendation", defaultEffort.textContent === "跟随默认（a-high）");
	ok("default model names the reported platform model", q('.inspector select[data-f="model"]').options[0].textContent === "跟随默认（model-A）");
	ok("current editing keeps a blue border distinct from enabled nodes", getComputedStyle(nodeByResp("repair")).borderTopColor !== getComputedStyle(nodeByResp("development")).borderTopColor);
	step = "committed provider change refreshes model list in place";
	const sharedProvider = q('.inspector select[data-f="provider"]');
	sharedProvider.focus();
	const roundBeforeProvider = q('.inspector input[data-f="round"]'), toggleBeforeProvider = q('.inspector button[data-f="enabled"]');
	const platformOptionsBefore = [...sharedProvider.options];
	sharedProvider.value = "zcode";
	fire(sharedProvider, "change");
	ok("provider remains the same object while dependencies load", q('.inspector select[data-f="provider"]') === sharedProvider && [...sharedProvider.options].every((o, i) => o === platformOptionsBefore[i]));
	ok("provider commit preserves round and toggle objects", q('.inspector input[data-f="round"]') === roundBeforeProvider && q('.inspector button[data-f="enabled"]') === toggleBeforeProvider);
	const selM = await until(() => {
		const m = q('.inspector select[data-f="model"]');
		return m && [...m.options].some(o => o.value === "model-B") ? m : null;
	}, 240);
	ok("model select refreshed to the committed provider", !!selM);
	ok("old provider model absent after commit", !!selM && ![...selM.options].some(o => o.value === "model-A"));
	ok("platform switch follows that platform's configured effort", q('.inspector .efforts button[data-e=""]').textContent === "跟随默认（b-high）" && !execOf(work, "repair").reasoningEffort);
	ok("platform switch recomputes the default model name", q('.inspector select[data-f="model"]').options[0].textContent === "跟随默认（model-B）");
	ok("provider focus survives dependent updates", document.activeElement === q('.inspector select[data-f="provider"]'));
	step = "committed model change fills only the effort row";
	selM.focus();
	const modelOptionsBefore = [...selM.options];
	selM.value = "model-B2";
	fire(selM, "change");
	ok("model commit preserves provider and model objects while efforts load", q('.inspector select[data-f="provider"]') === sharedProvider && q('.inspector select[data-f="model"]') === selM && [...selM.options].every((o, i) => o === modelOptionsBefore[i]));
	ok("model commit keeps the catalogue mounted", !q(".inspector .lockmsg.load") && !!q('.inspector select[data-f="model"]'));
	ok("model select holds committed value", q('.inspector select[data-f="model"]') && q('.inspector select[data-f="model"]').value === "model-B2");
	ok("only the effort row waits for the tuple's own answer", !!q(".inspector .efforts .hint") && /正在获取强度档/.test(q(".inspector .efforts .hint").textContent));
	ok("model wait removes the previous model effort choices", !q('.inspector .efforts button[data-e="b-low"]') && !q('.inspector .efforts button[data-e="b-high"]'));
	ok("model-specific efforts rendered", (await until(() => [...document.querySelectorAll(".inspector .efforts button")].some(b => b.textContent === "b2-high"), 240)) !== null);
	ok("big placeholder never appeared during the fill", !q(".inspector .lockmsg.load"));
	ok("model focus survives effort updates", document.activeElement === q('.inspector select[data-f="model"]'));
	ok("model change keeps effort following defaults", q('.inspector .efforts button[data-e=""]').classList.contains("on") && !execOf(work, "repair").reasoningEffort);
	ok("model switch keeps the platform's configured effort ahead of recommendations", q('.inspector .efforts button[data-e=""]').textContent === "跟随默认（b-high）");
	ok("explicit model does not replace the follow-default name", q('.inspector select[data-f="model"]').options[0].textContent === "跟随默认（model-B）");
	const effortButton = q('.inspector .efforts button[data-e="b2-high"]');
	click(effortButton);
	ok("effort choice preserves upstream controls and its own button", q('.inspector select[data-f="provider"]') === sharedProvider && q('.inspector select[data-f="model"]') === selM && q('.inspector input[data-f="round"]') === roundBeforeProvider && q('.inspector button[data-f="enabled"]') === toggleBeforeProvider && q('.inspector .efforts button[data-e="b2-high"]') === effortButton);
	ok("explicit effort is preserved in the draft", execOf(work, "repair").reasoningEffort === "b2-high" && q('.inspector .efforts button[data-e="b2-high"]').classList.contains("on"));
	click(q('.inspector .efforts button[data-e=""]'));
	ok("follow default clears the explicit effort", execOf(work, "repair").reasoningEffort === "" && q('.inspector .efforts button[data-e=""]').classList.contains("on"));
	ok("restoring follow default preserves the native configured value as display only", q('.inspector .efforts button[data-e=""]').textContent === "跟随默认（b-high）" && execOf(work, "repair").reasoningEffort === "");
	selM.blur();
	await poll();
	ok("polling preserves locally updated control objects", q('.inspector select[data-f="provider"]') === sharedProvider && q('.inspector select[data-f="model"]') === selM && q('.inspector input[data-f="round"]') === roundBeforeProvider && q('.inspector button[data-f="enabled"]') === toggleBeforeProvider);

	step = "a new model tuple fills its own effort row once";
	const selM2 = q('.inspector select[data-f="model"]');
	selM2.value = "model-B";
	fire(selM2, "change");
	ok("new model tuple keeps the catalogue mounted", !q(".inspector .lockmsg.load") && !!q('.inspector select[data-f="model"]'));
	ok("new model tuple waits only in the effort row", !!q(".inspector .efforts .hint") && /正在获取强度档/.test(q(".inspector .efforts .hint").textContent));
	ok("new model tuple efforts rendered", (await until(() => [...document.querySelectorAll(".inspector .efforts button")].some(b => b.textContent === "b-high"), 240)) !== null);
	step = "revisiting a cached model tuple never refetches";
	const selM3 = q('.inspector select[data-f="model"]');
	selM3.value = "model-B2";
	fire(selM3, "change");
	ok("cached model tuple renders efforts instantly", (await until(() => [...document.querySelectorAll(".inspector .efforts button")].some(b => b.textContent === "b2-high"), 30)) !== null);
	ok("cached model tuple keeps the catalogue mounted", !q(".inspector .lockmsg.load"));
	step = "reversed same-node responses keep only latest form";
	// The provider stays mounted while its slower response is in flight;
	// reversing that same control must give ownership to the latest choice.
	const selP1 = q('.inspector select[data-f="provider"]');
	selP1.value = "codex";
	fire(selP1, "change");
	selP1.value = "zcode";
	fire(selP1, "change");
	// The codex response arrives late server-side; it must not repopulate the
	// newer zcode form nor duplicate the round field.
	const settled = await until(() => {
		const m = q('.inspector select[data-f="model"]');
		return m && [...m.options].some(o => o.value === "model-B") && ![...m.options].some(o => o.value === "model-A") ? m : null;
	}, 400);
	ok("stale slower provider response did not overwrite", !!settled);
	ok("provider select holds latest committed value", settled && q('.inspector select[data-f="provider"]').value === "zcode");
	ok("round field rendered exactly once", document.querySelectorAll('.inspector input[data-f="round"]').length === 1);
	// The late codex reply still lands in the cache — under its own tuple,
	// where it can never reach the rendered zcode form.
	const staleEntry = await until(() => Object.values(optCache).find(o => o.platform === "codex" && o.catalogue) || null, 240);
	ok("stale provider response isolated in its own tuple", !!staleEntry && !!staleEntry.catalogue && staleEntry.catalogue.models.some(m => m.value === "model-A"));
	ok("settled stale reply leaves the latest provider and model controls mounted", q('.inspector select[data-f="provider"]') === selP1 && selP1.value === "zcode" && q('.inspector select[data-f="model"]') === settled);
	step = "saved unrecognized provider stays visible marked";
	click(row("devin配置"));
	const discard = await until(() => q(".dlg"), 60);
	if (discard) {
		click(btn(discard, "放弃修改"));
		await until(() => !q(".dlg"), 60);
	}
	await until(() => q("#cfgTitle").textContent === "devin配置", 60);
	click(nodeByResp("repair"));
	const pSel2 = await until(() => q('.inspector select[data-f="provider"]'), 240);
	const devOpt = pSel2 && [...pSel2.options].find(o => o.value === "devin");
	ok("saved unrecognized provider marked and disabled", !!devOpt && devOpt.disabled && /未识别/.test(devOpt.textContent));
	ok("unrecognized platform names the PATH check", !!devOpt && devOpt.title === "未识别执行程序；请检查 PATH 或指定程序完整路径");
	ok("saved unrecognized provider stays selected", !!devOpt && devOpt.selected && pSel2.value === "devin");
	ok("follow-default provider label keeps the run platform", !!pSel2 && /codex/.test(pSel2.options[0].textContent) && !/未识别/.test(pSel2.options[0].textContent));
	ok("empty catalogue keeps only the default model entry", !!q('.inspector select[data-f="model"]') && q('.inspector select[data-f="model"]').options.length === 1);
	ok("unreported effort list noted", (await until(() => {
		const h = q(".inspector .efforts .hint");
		return h && /该平台未报告强度档/.test(h.textContent) ? h : null;
	}, 60)) !== null);
	if (pSel2) {
		pSel2.value = "codex";
		fire(pSel2, "change");
		const fixed = await until(() => {
			const m = q('.inspector select[data-f="model"]');
			return m && [...m.options].some(o => o.value === "model-A") ? m : null;
		}, 240);
		ok("switching to an adaptered platform restores the form", !!fixed);
	}
	step = "saved host provider renders 宿主（主代理）";
	click(row("宿主配置"));
	const discard2 = await until(() => q(".dlg"), 60);
	if (discard2) {
		click(btn(discard2, "放弃修改"));
		await until(() => !q(".dlg"), 60);
	}
	await until(() => q("#cfgTitle").textContent === "宿主配置", 60);
	click(nodeByResp("repair"));
	const bad = await until(() => {
		const lm = q(".inspector .lockmsg:not(.load)");
		return lm && /宿主（主代理）/.test(lm.textContent) ? lm : null;
	}, 240);
	ok("host provider renders 宿主（主代理）", !!bad);
	ok("host label keeps the provider name", !!bad && /default/.test(bad.textContent));
	ok("no raw adapter error dumped", !(q("#insp") && /has no execution selection adapter/.test(q("#insp").textContent)));
	const pSel = await until(() => q('.inspector select[data-f="provider"]'), 60);
	ok("host never listed as a selectable platform", !!pSel && ![...pSel.options].some(o => /default|宿主/.test(o.textContent)));
	ok("unset entry shown while value is a host", !!pSel && pSel.selectedIndex >= 0 && /未选定执行平台/.test(pSel.options[pSel.selectedIndex].textContent) && pSel.value === "");
	if (pSel) {
		pSel.value = "codex";
		fire(pSel, "change");
		const fixed2 = await until(() => {
			const m = q('.inspector select[data-f="model"]');
			return m && [...m.options].some(o => o.value === "model-A") ? m : null;
		}, 240);
		ok("host path also recovers on an adaptered platform", !!fixed2);
		ok("host recovery keeps the platform control with an accurate run-default label", q('.inspector select[data-f="provider"]') === pSel && /跟随 run 默认/.test(pSel.options[0].textContent) && /codex/.test(pSel.options[0].textContent));
	}
	step = "manual directory refresh preserves draft and retries errors";
	const explicitModel = q('.inspector select[data-f="model"]');
	explicitModel.value = "model-A";
	fire(explicitModel, "change");
	await until(() => !q('.inspector button[data-f="refresh-options"]').disabled, 240);
	const beforeRefresh = JSON.stringify(work), beforeDirty = dirtyShown();
	const modelFocus = q('.inspector select[data-f="model"]');
	modelFocus.focus();
	const refresh = q('.inspector button[data-f="refresh-options"]');
	click(refresh);
	click(refresh);
	ok("manual refresh disables repeated requests while loading", refresh.disabled && /正在获取/.test(refresh.textContent));
	ok("manual refresh leaves current selections mounted", q('.inspector select[data-f="model"]').value === "model-A");
	ok("refresh failure keeps a retry button", (await until(() => q('.inspector input[data-f="exec:model"]') && !q('.inspector button[data-f="refresh-options"]').disabled, 240)) !== null);
	ok("failure preserves the explicit model", q('.inspector input[data-f="exec:model"]').value === "model-A" && JSON.stringify(work) === beforeRefresh);
	const retryFocus = q('.inspector input[data-f="exec:model"]');
	retryFocus.focus();
	click(q('.inspector button[data-f="refresh-options"]'));
	const refreshedModel = await until(() => {
		const m = q('.inspector select[data-f="model"]');
		return m && m.options[0].textContent === "跟随默认（快速 · fast）" ? m : null;
	}, 240);
	ok("retry obtains refreshed native names and maps the default label", !!refreshedModel);
	ok("refreshed catalogue preserves explicit model and draft", !!refreshedModel && refreshedModel.value === "model-A" && JSON.stringify(work) === beforeRefresh && dirtyShown() === beforeDirty);
	ok("refreshed effort still follows the configured native value", q('.inspector .efforts button[data-e=""]').textContent === "跟随默认（a-high）");
	refreshedModel.focus();
	click(q('.inspector button[data-f="refresh-options"]'));
	await until(() => !q('.inspector button[data-f="refresh-options"]').disabled, 240);
	ok("successful refresh preserves the focused model control", document.activeElement === q('.inspector select[data-f="model"]'));
	ok("successful refresh preserves the dirty draft and selections", JSON.stringify(work) === beforeRefresh && q('.inspector select[data-f="model"]').value === "model-A");
	setExec(work, "development", { provider: "codex", model: "model-A" });
	click(nodeByResp("development"));
	ok("another node shares the refreshed catalogue without loading", !q('.inspector .lockmsg.load') && q('.inspector select[data-f="model"]').options[0].textContent === "跟随默认（快速 · fast）");

	step = "late option replies respect current node locks";
	click(nodeByResp("repair"));
	const projected = await loadState(), previousRuns = projected.runs, previousRunID = runID;
	const lockState = { node: "repair", enabled: true, editable: true };
	projected.runs = [{ runId: "options-lock", status: "RUNNING", configuration: editing, nodes: [lockState] }];
	runID = "options-lock";
	render();
	const lockFetch = window.fetch;
 window.fetch = (url,init) => String(url) === stateURL ? Promise.resolve(new Response(JSON.stringify(projected), {status:200,headers:{"Content-Type":"application/json"}})) : lockFetch(url,init);
 const lockingProvider = q('.inspector select[data-f="provider"]');
	lockingProvider.value = "zcode";
	fire(lockingProvider, "change");
	lockState.editable = false;
	await until(() => q('.inspector select[data-f="model"]') && !q('.inspector button[data-f="refresh-options"]').disabled, 240);
	ok("late response keeps retained provider and new model fields locked", q('.inspector select[data-f="provider"]') === lockingProvider && lockingProvider.disabled && q('.inspector select[data-f="model"]').disabled && [...document.querySelectorAll('.inspector .efforts button')].every(b => b.disabled));
	ok("read-only option refresh remains available for a locked node", !q('.inspector button[data-f="refresh-options"]').disabled);
	window.fetch = lockFetch;
	projected.runs = previousRuns;
	runID = previousRunID;
	render();

	fin();
	return;
}

if (params.get("probe") === "zoomfit") {
	// CSS transitions do not advance under virtual time; geometry assertions
	// read the final transform, so kill transitions for this probe only.
	const noAnim = document.createElement("style");
	noAnim.textContent = "*{transition:none!important;animation:none!important}";
	document.head.appendChild(noAnim);
	await until(() => document.querySelectorAll(".node").length >= 4);
	const scale = () => {
		const m = /scale\(([-0-9.]+)\)/.exec(q("#world").style.transform || "");
		return m ? parseFloat(m[1]) : null;
	};
	await until(() => scale() !== null, 120);
	ok("fit zoom stays above the readability floor", scale() >= 0.8);
	step = "overflowed fit anchors the first column";
	// The graph is wider than the canvas at the fit floor; with no clicked
	// node the fit pins the content's left edge to the margin. The drawer is
	// an overlay that covers the canvas's left edge while open, so the
	// leftmost column must land right of the drawer's measured width.
	const leftCol = q('.node[data-key="n-product-review"]');
	const leftRect = leftCol && leftCol.getBoundingClientRect();
	const dr = q("#drawer"), edge = dr && dr.classList.contains("open") ? dr.offsetWidth : 0;
	ok("first column stays clear of the drawer (L" + (leftRect ? Math.round(leftRect.left) : "absent") + ")", !!leftRect && leftRect.left >= edge + 29);
	step = "clicked repeated node stays visible at minimum fit";
	const far = q('.node[data-key="sl-dev-z-za"]');
	ok("repeated slice node instance present", !!far);
	if (far) {
		click(far);
		const opened = await until(() => q(".inspector.open"), 240);
		ok("inspector opened on clicked node", !!opened);
		// Each render rebuilds node elements; re-query the same instance key
		// once the fit animation class has cleared so the transform is final.
		const again = await until(() => {
			const n = q('.node[data-key="sl-dev-z-za"]');
			const r = n && n.getBoundingClientRect();
			return r && r.width > 0 && getComputedStyle(q("#world")).transform !== "none" ? n : null;
		}, 240);
		ok("clicked instance re-rendered", !!again);
		ok("fit stays at or above the readability floor after picking (z=" + scale() + ")", scale() >= 0.8);
		const r = again.getBoundingClientRect(), c = q("#canvas").getBoundingClientRect();
		ok("clicked slice node's center stays inside the canvas (node " + Math.round(r.left) + ".." + Math.round(r.right) + "x" + Math.round(r.top) + ".." + Math.round(r.bottom) + " canvas " + Math.round(c.right) + "x" + Math.round(c.bottom) + ")",
			r.left + r.width / 2 >= c.left && r.left + r.width / 2 <= c.right &&
			r.top + r.height / 2 >= c.top && r.top + r.height / 2 <= c.bottom);
	}
	fin();
	return;
}

if (params.get("probe") === "intakectx") {
	await until(() => document.querySelectorAll(".node").length >= 1);
	ok("intake opens the active configuration", q("#cfgTitle").textContent === "新受理");
	ok("intake footer shows the select action", pickShown());
	ok("run selector hidden during intake", !q("#runSel") || q("#runSel").style.display === "none");
	ok("intake header announces a new run", !!(q("#runinfo") && q("#runinfo").textContent.includes("受理阶段/新建run")));
	ok("intake without a draft announces the pending route", !!q('.node[data-key="n-dev"]') && q('.node[data-key="n-dev"]').textContent.includes("待拟定"));
	ok("intake without a draft invents no batches or slices", document.querySelectorAll('.node[data-resp="development"]').length === 1 && !q('.node[data-key^="sl-"]') && !q('.node[data-key="op-merge"]'));
	const pendingNodes = [...document.querySelectorAll(".node")].map(n => ({ x: parseFloat(n.style.left), y: parseFloat(n.style.top), w: n.offsetWidth, h: n.offsetHeight }));
	ok("pending route node boxes do not overlap", pendingNodes.every((a, i) => pendingNodes.slice(i + 1).every(b => a.x + a.w <= b.x || b.x + b.w <= a.x || a.y + a.h <= b.y || b.y + b.h <= a.y)));
	for (const id of ["product-review", "start-readiness", "development", "qa-blackbox", "qa-whitebox", "gate", "repair"]) {
		click(nodeByResp(id));
		const tg = await until(() => q(".inspector .tg"), 60);
		ok("intake keeps " + id + " editable", !!tg && tg.disabled === false);
		esc();
		await until(() => !q(".inspector.open"), 60);
	}
	// The configuration bound to the still-running run is editable in intake.
	click(row("工作"));
	ok("bound configuration selectable in intake", (await until(() => q("#cfgTitle").textContent === "工作" && !dirtyShown(), 90)) !== null);
	click(nodeByResp("qa-blackbox"));
	click(await until(() => q(".inspector .tg"), 60));
	ok("edit marks dirty", (await until(() => dirtyShown(), 60)) !== null);
	click(q("#save"));
	await until(() => !!q("#saveBar .savebar"), 90);
	click(row("工作"));
	ok("saved over the bound configuration", (await until(() => !dirtyShown(), 180)) !== null);
	// Leave the draft dirty, then let the test supersede the candidate.
	click(nodeByResp("repair"));
	click(await until(() => q(".inspector .tg"), 60));
	await until(() => dirtyShown(), 60);
	await ready();
	const ended = await untilReal(() => q(".closed"), 1200);
	ok("superseded intake ends the selection with its reason", !!(ended && /受理候选已失效/.test(ended.textContent) && /本次选择已结束/.test(ended.textContent)));
	ok("superseded intake drops the select action", !pickShown());
	fin();
	return;
}
if (params.get("probe") === "polling") {
	await must(() => row("备选") && pickShown(), "intake list is ready");
	const listed = row("备选");
	for (let n = 0; n < 3; n++) {
		await poll();
	}
	ok("polls without a change keep the list item", row("备选") === listed);
	click(listed);
	await must(() => editing === "备选" && q("#msg").textContent.includes("以「备选」"), "the kept item selects its configuration");
	const externally = async body => {
		await api.post("/api/configurations", { root: BOOT.root, scope: "project", expected: (await state()).revisions, ...body });
		await poll();
	};
	step = "focused inspector field";
	click(nodeByResp("product-review"));
	const round = () => q('#insp input[data-f="round"]');
	await until(round);
	const typing = round(), original = typing.value;
	typing.focus();
	typing.value = "5";
	const { configuration } = structuredClone(option("备选"));
	configuration.roundLimits = { ...configuration.roundLimits, "product-review": 7 };
	await externally({ operation: "save", name: "备选", candidate: configuration, overwrite: true });
	ok("an external change keeps the focused field", round() === typing && document.activeElement === typing && typing.value === "5");
	ok("an external change updates the confirmed version", q("#msg").textContent.includes(panelSemantics.env.state.revisions.project.slice(0, 12)));
	typing.value = original;
	typing.blur();
	await must(() => round().value === "7", "leaving the field shows the external value");
	step = "focused save bar field";
	setVal(round(), "4");
	fire(round(), "change");
	click(q("#save"));
	const name = await until(() => q("#saveBar input[type=text]"));
	name.focus();
	await externally({ operation: "copy", source: "备选" });
	const copied = panelSemantics.env.state.configurations.find(o => ![BUILTIN, "全量路线", "面板", "备选"].includes(o.name)).name;
	ok("an external configuration joins the list", !!row(copied));
	name.blur();
	await must(() => [...q('#saveBar select[aria-label="保存到已有配置"]').options].some(o => o.textContent.startsWith(copied)), "leaving the save bar offers the external configuration");
	fin();
	return;
}
if (params.get("probe") === "endedrun") {
	await must(() => q("#runSel").options.length === 3, "ended and unreadable runs are listed");
	const selector = q("#runSel");
	const unreadable = [...selector.options].find(o => o.value === "unreadable-run");
	ok("an unreadable run cannot be selected", unreadable.disabled && selector.value === "");
	ok("its option stays short and carries the reason as a hint", /无法读取$/.test(unreadable.textContent) && /request JSON is invalid/.test(unreadable.title));
	const reason = q("#runErrors").firstElementChild;
	ok("the reason is visible beside the selector", /无法读取：request JSON is invalid/.test(reason.textContent) && reason.getBoundingClientRect().width > 0);
	selector.value = "ended-run";
	fire(selector, "change");
	await must(() => q("#cfgTitle").textContent === "备选", "ended run opens its configuration");
	await must(() => /运行已结束/.test(q("#banner").textContent), "the ended run hands over to the library");
	await poll();
	ok("the header and selector show the library", q("#runinfo").textContent === "配置库管理" && q("#runSel").value === "");
	fin();
	return;
}
if (params.get("probe") === "boundruns") {
	await until(() => document.querySelectorAll(".cfg").length >= 1);
	const card = row("别的");
	// The drawer slide-in is a compositor transform transition that never
	// produces frames under --dump-dom; pin it to its open state so geometry
	// asserts measure the resting layout instead of a frozen animation frame.
	const dr = q("#drawer");
	dr.style.transition = "none";
	void dr.offsetWidth;
	const badge = card && card.querySelector(".boundruns summary.badge");
	ok("crowded binding collapses to a count", !!badge && /绑定 3 个 run/.test(badge.textContent));
	ok("collapsed badge does not spill run labels", !!badge && !/run ghost/.test(badge.textContent));
	const title0 = q("#cfgTitle").textContent;
	click(badge);
	const cardNow = () => row("别的");
	const list = await until(() => {
		const c = cardNow();
		const d = c && c.querySelector(".boundruns[open]");
		return d && d.querySelectorAll("div").length === 3 ? d : null;
	}, 60);
	ok("badge expands the full run list", !!list);
	ok("expanded list carries every run label", !!list && [...list.querySelectorAll("div")].every(d => /run ghost-\d/.test(d.textContent)));
	ok("badge click did not pick the configuration", q("#cfgTitle").textContent === title0);
	if (list) {
		const c = cardNow();
		c.scrollIntoView({ block: "nearest" });
		const d = c.querySelector(".boundruns[open]");
		const lr = d.getBoundingClientRect(), cr = c.getBoundingClientRect();
		ok("expanded list stays inside the card (list L" + Math.round(lr.left) + " R" + Math.round(lr.right) + " card L" + Math.round(cr.left) + " R" + Math.round(cr.right) + ")",
			lr.left >= cr.left - 1 && lr.right <= cr.right + 1);
	}
	ok("no horizontal overflow after expansion", document.documentElement.scrollWidth <= window.innerWidth + 1);
	ok("drawer open for card geometry", !!q(".drawer.open"));
	insideViewport(cardNow(), "expanded config card");
	// A state poll rebuilds the list; re-query rather than hold a stale node.
	const open2 = await until(() => {
		const c = row("别的");
		return c && c.querySelector(".boundruns[open]") ? c : null;
	}, 50);
	ok("expansion survives a state poll", !!open2);
	click(open2 && open2.querySelector("summary.badge"));
	ok("badge collapses the list again", (await until(() => {
		const c = row("别的");
		return c && !c.querySelector(".boundruns[open]");
	}, 40)) !== null);
	fin();
	return;
}

if (window.__PANEL__ && window.__PANEL__.mode === "intake") {
	await until(() => pickShown() || q(".closed"), 300);
	ok("intake footer shows select", pickShown());
	await ready();
	const ended = await untilReal(() => q(".closed"), 1200);
	ok("superseded removes select and ends the selection", !!ended && !pickShown());
	ok("ended page names expiry", !!(ended && /失效/.test(ended.textContent)));
	const r = await fetch("/api/window/select", { method: "POST", headers: { "Content-Type": "application/json", "X-Formal-Gates-Token": window.__PANEL__.token }, body: JSON.stringify({ window: window.__PANEL__.window, configuration: "默认" }) }).then(x => x.json());
	ok("stale select reports superseded", !!(r.ok && r.result && r.result.status === "superseded"));
	fin();
	return;
}

// library window flows
await until(() => document.querySelectorAll(".node").length >= 1);
step="drawer opens by default";
ok("drawer opens by default", !!q(".drawer.open"));
step="settings row rendered";
ok("settings row rendered", !!q("#setrow input[type=checkbox]"));
ok("panel has no idle timeout editor", !q("#setrow input[type=number]"));

// panel settings write through the real API
const sel = q("#setrow input[type=checkbox]");
click(sel);
const st2 = await until(async () => {
	const s = await state();
	return s.effective && s.effective.values && s.effective.values.panelSelection === false ? s : null;
});
step="panelSelection persisted via /api/settings";
ok("panelSelection persisted via /api/settings", !!st2);
await must(() => !sel.isConnected && q("#setrow input[type=checkbox]")?.checked === false, "panelSelection refresh completes");

// builtin copy creates an editable copy with a real scope
click(btn(row("默认"), "复制"));
const copy = await until(() => row("默认 副本"));
step="builtin copy creates 默认 副本";
ok("builtin copy creates 默认 副本", !!copy);
step="copy carries scope badge";
ok("copy carries scope badge", !!(copy && copy.querySelector(".badge.end") && /用户|项目/.test(copy.querySelector(".badge.end").textContent)));

// select copy; toggle the gate node; dirty guard on switch
click(row("默认 副本"));
await until(() => q("#cfgTitle").textContent === "默认 副本");
click(nodeByResp("gate"));
const enabled = await until(() => q('.inspector button.tg[data-f="enabled"]'));
click(enabled);
step="edit marks draft dirty";
ok("edit marks draft dirty", await until(() => q("#dirtyBadge") && q("#dirtyBadge").style.display !== "none", 20) !== null);

click(row("默认"));
const dlg1 = await until(() => q(".dlg"));
step="dirty switch opens Save/Discard/Cancel dialog";
ok("dirty switch opens Save/Discard/Cancel dialog", !!(dlg1 && btn(dlg1, "取消") && btn(dlg1, "放弃修改") && btn(dlg1, "保存")));
click(btn(dlg1, "取消"));
await until(() => !q(".dlg"));
step="cancel keeps editing target and draft";
ok("cancel keeps editing target and draft", q("#cfgTitle").textContent === "默认 副本" && q("#dirtyBadge").style.display !== "none");

click(row("默认"));
const dlg2 = await until(() => q(".dlg"));
click(btn(dlg2, "放弃修改"));
await until(() => q("#cfgTitle").textContent === "默认" && !q(".dlg"));
step="discard switches cleanly";
ok("discard switches cleanly", q("#dirtyBadge").style.display === "none");

// internal close on a dirty draft prompts and cancel preserves
click(row("默认 副本"));
await until(() => q("#cfgTitle").textContent === "默认 副本");
click(nodeByResp("gate"));
const enabled2 = await until(() => q('.inspector button.tg[data-f="enabled"]'));
click(enabled2);
click(q("#winClose"));
const dlg3 = await until(() => q(".dlg"));
step="internal close guards dirty draft";
ok("internal close guards dirty draft", !!(dlg3 && btn(dlg3, "取消")));
click(btn(dlg3, "取消"));
step="close cancel keeps draft";
ok("close cancel keeps draft", q("#dirtyBadge").style.display !== "none");

// save drawer: current named entry writes in one click
click(q("#save"));
await until(() => !!q("#saveBar .savebar"), 30);
click(row("默认 副本"));
step="save-mode current target writes without extra confirm";
ok("save-mode current target writes without extra confirm", (await until(() => q("#dirtyBadge").style.display === "none")) !== null && !q(".dlg"));

// dirty again; save-mode other target asks once then overwrites
click(nodeByResp("repair"));
const enabled3 = await until(() => q('.inspector button.tg[data-f="enabled"]'));
click(enabled3);
click(q("#save"));
await until(() => !!q("#saveBar .savebar"), 30);
step="builtin remains a save target";
ok("builtin remains a save target", row("默认") && !row("默认").classList.contains("skip"));
click(row("工作"));
const dlg4 = await until(() => q(".dlg"));
step="other target requires overwrite confirm";
ok("other target requires overwrite confirm", !!(dlg4 && btn(dlg4, "覆盖")));
click(btn(dlg4, "覆盖"));
step="overwrite switched editing to target";
ok("overwrite switched editing to target", (await until(() => q("#cfgTitle").textContent === "工作" && q("#dirtyBadge").style.display === "none")) !== null);

// save-as-new through the drawer name field
click(nodeByResp("gate"));
const enabled4 = await until(() => q('.inspector button.tg[data-f="enabled"]'));
click(enabled4);
click(q("#save"));
const nameInput = await until(() => q("#saveBar input[type=text]"));
setVal(nameInput, "新配置");
fire(nameInput, "change");
click(btn(q("#saveBar"), "存为新配置"));
step="new configuration persisted";
ok("new configuration persisted", (await until(() => q("#cfgTitle").textContent === "新配置" && q("#dirtyBadge").style.display === "none")) !== null && (await state()).configurations.some(c => c.name === "新配置"));

// typing survives refresh polls
click(nodeByResp("start-readiness"));
const limit = await until(() => q(".inspector input[type=number]"));
limit.focus();
setVal(limit, "9");
await sleep(4600);
const cur = q(".inspector input[type=number]");
step="focused input keeps value across polls";
ok("focused input keeps value across polls", !!cur && cur.value === "9" && document.activeElement === cur);

step = "chrome text not selectable";
ok("node text is not user-selectable", !!q(".node") && getComputedStyle(q(".node")).userSelect === "none");
ok("input text stays selectable", !!cur && getComputedStyle(cur).userSelect !== "none");

// run selector: only a real two-run fixture may claim a switch
const runSel = q("#runSel");
if (runSel && runSel.style.display !== "none" && runSel.options.length > 1) {
	const first = q("#runinfo").textContent;
	runSel.value = runSel.options[1].value;
	fire(runSel, "change");
	ok("run selector rebinds view", (await until(() => q("#runinfo") && q("#runinfo").textContent !== first)) !== null);
} else {
	skip("run selector rebinds view (single-run fixture)");
}

await ready();
results.push("END");
renderResults();
} catch (e) {
	let p = document.querySelector("#domresult");
	if (!p) {
		p = document.createElement("pre");
		p.id = "domresult";
		document.body.appendChild(p);
	}
	p.textContent = "RESULT\nFAIL driver-crashed step=" + step + " err=" + (e && e.message) + " @" + (e && e.stack && e.stack.split("\n")[1]);
}
})();
