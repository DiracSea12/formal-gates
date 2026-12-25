// Test-only CDP driver for ui_dom_test: launches the installed Chromium
// headless with real device metrics (Emulation.setDeviceMetricsOverride),
// navigates to the panel window, and prints the driver's RESULT block once
// the in-page script finishes. No production code knows about this file.
// Usage: node cdp_probe.js <browserPath> <url> <width> <height> [shotPath] <profilePath>
"use strict";
const { spawn } = require("child_process");
const fs = require("fs"), path = require("path");

const [bin, url, w = "390", h = "844", shotPath = "", profile, ...browserArgs] = process.argv.slice(2);
const width = parseInt(w), height = parseInt(h);
if (!profile) throw new Error("profile directory must be owned by the Go fixture");
// CI Linux runners restrict unprivileged user namespaces, so the headless
// browser runs without the OS sandbox; it only loads the local test page.
const proc = spawn(bin, [
	...browserArgs,
	"--window-size=" + width + "," + height,
	"--remote-debugging-port=0", "about:blank",
], { stdio: ["ignore", "ignore", "pipe"] });
const sleep = ms => new Promise(r => setTimeout(r, ms));
// A browser that never starts is diagnosed from its own exit status and
// stderr tail; a loaded runner can take far longer than a few seconds to
// publish the debugging port.
let childStatus = "", stderrTail = "";
proc.on("error", e => { childStatus = "spawn error: " + (e && e.message); });
const exited = new Promise(resolve => proc.on("exit", (code, signal) => {
	childStatus = "browser exit=" + code + (signal ? " signal=" + signal : "");
	resolve();
}));
proc.stderr.on("data", d => { stderrTail = (stderrTail + d).slice(-2000); });
const bail = msg => {
	const detail = [childStatus, stderrTail.replace(/\s+/g, " ").trim().slice(-600)].filter(Boolean);
	console.log("RESULT\nFAIL cdp-probe " + msg + (detail.length ? " (" + detail.join("; ") + ")" : ""));
};

// Startup waits up to 180s: when parallel tests saturate the machine a
// headless browser can take minutes to publish its port, and only a browser
// that never starts is a failure.
async function devtoolsPort() {
	const f = path.join(profile, "DevToolsActivePort");
	for (let i = 0; i < 1800; i++) {
		try { const t = fs.readFileSync(f, "utf8").split("\n"); if (t[0]) return parseInt(t[0]); } catch {}
		if (childStatus) break;
		await sleep(100);
	}
	throw new Error("no DevToolsActivePort file" + (childStatus ? "" : " (browser still running after 180s)"));
}

(async () => {
	const port = await devtoolsPort();
	let page;
	for (let i = 0; i < 50 && !page; i++) {
		const list = await (await fetch(`http://127.0.0.1:${port}/json/list`)).json().catch(() => []);
		page = list.find(t => t.type === "page");
		if (!page) await sleep(150);
	}
	if (!page) throw new Error("no page target");
	const ws = new WebSocket(page.webSocketDebuggerUrl);
	let seq = 0;
	const pending = new Map();
	ws.onmessage = ev => { const m = JSON.parse(ev.data); if (m.id && pending.has(m.id)) { pending.get(m.id)(m); pending.delete(m.id); } };
	// A browser that dies mid-run closes the socket. The requests it still owes,
	// and any later ones, fail; a dying browser's exit status follows shortly
	// and joins the report.
	let closed = false;
	const lost = async () => {
		await Promise.race([exited, sleep(5000)]);
		return { error: "browser connection closed" };
	};
	ws.onclose = () => {
		closed = true;
		for (const reply of pending.values()) lost().then(reply);
	};
	const send = (method, params) => new Promise((res, rej) => {
		const reply = m => m.error ? rej(new Error(JSON.stringify(m.error))) : res(m.result);
		if (closed) return lost().then(reply);
		const id = ++seq;
		pending.set(id, reply);
		ws.send(JSON.stringify({ id, method, params: params || {} }));
	});
	await new Promise((r, j) => { ws.onopen = r; ws.onerror = j; });
	const footer = new URL(url).searchParams.get("probe") === "footer";
	await send("Emulation.setDeviceMetricsOverride", { width, height, deviceScaleFactor: footer ? Number(new URL(url).searchParams.get("scale") || 1) : 1, mobile: !footer });
	// Only a page that has the focus sends focus events.
	await send("Emulation.setFocusEmulationEnabled", { enabled: true });
	await send("Page.enable");
	await send("Page.navigate", { url });
	if (footer) {
		console.log(await require("./footer_hit_targets.js")(send, url));
		ws.close();
		return;
	}
	// Wait until #domresult reports END or a driver crash.
	const deadline = Date.now() + 110000;
	for (;;) {
		await sleep(500);
		const r = await send("Runtime.evaluate", { expression: "(document.querySelector('#domresult')||{}).textContent || ''", returnByValue: true });
		const text = (r && r.result && r.result.value) || "";
		if (/END|driver-crashed/.test(text)) { console.log(text); break; }
		if (Date.now() > deadline) { console.log("RESULT\nFAIL cdp-probe-timeout\n" + text); break; }
	}
	if (shotPath) await sleep(1500);
	if (shotPath) {
		const shot = await send("Page.captureScreenshot", { format: "png" });
		fs.writeFileSync(shotPath, Buffer.from(shot.data, "base64"));
	}
	try { ws.close(); } catch {}
})().catch(e => bail(e && e.message)).finally(() => {
	// The Go fixture joins the entire owned process tree after this driver exits.
	process.stdout.end(() => process.exit(0));
});
