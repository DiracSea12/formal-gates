"use strict";
const boot = window.__PANEL__;
const content = document.getElementById("content"), form = document.getElementById("decisionForm"), error = document.getElementById("error");
let prompt;
async function request(path, body) {
  const response = await fetch(path, body === undefined ? {} : {method:"POST",headers:{"Content-Type":"application/json","X-Formal-Gates-Token":boot.token},body:JSON.stringify(body)});
  const value = await response.json();
  if (!response.ok) { const failure=new Error(value.error || "无法读取当前审查意见"); failure.status=response.status; throw failure; }
  return value;
}
function section(title, text) {
  if (text === undefined || text === null || text === "") return;
  const item = document.createElement("section"), heading = document.createElement("h2"), body = document.createElement("pre");
  heading.textContent = title; body.textContent = Array.isArray(text) ? text.join("\n") : String(text);
  item.append(heading, body); content.append(item);
}
async function close() { await request("/api/window/close", {window:boot.window}); window.close(); }
form.addEventListener("submit", async event => {
  event.preventDefault();
  if (!prompt || !event.submitter || !form.reportValidity()) return;
  for (const button of form.querySelectorAll("button")) button.disabled = true;
  error.textContent = "";
  try {
    const {runId, requestId, action, resultDigest, findingDigest, effectiveRevision} = prompt;
    await request("/api/reviews/disposition", {runId, requestId, action, resultDigest, findingDigest, effectiveRevision, decision:event.submitter.value, reason:document.getElementById("reason").value});
    try { await load(); } catch (failure) { if (failure.status===409) { await close(); return; } throw failure; }
    document.getElementById("reason").value="";
    for (const button of form.querySelectorAll("button")) button.disabled=false;
  } catch (failure) { error.textContent = failure.message; for (const button of form.querySelectorAll("button")) button.disabled = false; }
});
document.getElementById("cancel").addEventListener("click", () => close().catch(failure => {error.textContent=failure.message;}));
async function load() {
  const value=await request("/api/review-prompt?window="+encodeURIComponent(boot.window));
  prompt = value;
  content.replaceChildren();
  document.getElementById("title").textContent = (value.action === "product-review" ? "产品审" : "技术审")+" · 意见确认";
  section("原结论 · "+value.status, value.message);
  const finding=value.finding;
  section("原意见 · "+finding.severity, finding.message);
  for (const [key,label] of [["severityRationale","定级理由"],["category","分类"],["requirement","需求依据"],["normalPath","正常路径"],["actualError","实际问题"],["deferralImpact","搁置影响"],["locations","证据位置"]]) section(label,finding[key]);
  for (const [key,text] of Object.entries(finding.verification || {})) section("原核验 · "+key,text);
  content.scrollTop=0;
}
load().catch(failure => {error.textContent=failure.message;for(const button of form.querySelectorAll("button[type=submit]"))button.disabled=true;});
setInterval(() => request("/api/window/heartbeat",{window:boot.window}).catch(()=>{}),2000);
