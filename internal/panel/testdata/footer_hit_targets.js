"use strict";

// Exercise viewport hit testing and trusted pointer input through the real
// configuration save and intake selection handlers.
module.exports = async function footerHitTargets(send, url) {
	const lines = [], sleep = ms => new Promise(resolve => setTimeout(resolve, ms));
	const evaluate = async expression => {
		const value = await send("Runtime.evaluate", { expression, returnByValue: true, awaitPromise: true });
		if (value.exceptionDetails) throw new Error(JSON.stringify(value.exceptionDetails));
		return value.result.value;
	};
	const until = async predicate => {
		for (let attempt = 0; attempt < 300; attempt++) {
			if (await evaluate(predicate)) return;
			await sleep(50);
		}
		throw new Error("condition did not become true: " + predicate);
	};
	const check = (name, pass) => { lines.push((pass ? "PASS " : "FAIL ") + name); return pass; };
	const click = async selector => {
		const rect = await evaluate(`document.querySelector(${JSON.stringify(selector)}).getBoundingClientRect().toJSON()`);
		const x = new URL(url).searchParams.get("edge") === "left" ? rect.left + 2 : rect.right - 2;
		const y = rect.top + rect.height / 2;
		await send("Input.dispatchMouseEvent", { type: "mouseMoved", x, y });
		await send("Input.dispatchMouseEvent", { type: "mousePressed", x, y, button: "left", clickCount: 1 });
		await send("Input.dispatchMouseEvent", { type: "mouseReleased", x, y, button: "left", clickCount: 1 });
	};
	await until(`document.querySelector('#apply')?.textContent === '选择并启动' && document.querySelector('#cfgTitle')?.textContent === '面板'`);
	await sleep(450);
	const targets = await evaluate(`['save','apply'].map(id => {
		const button = document.getElementById(id), rect = button.getBoundingClientRect();
		let hits = true;
		for (let y = rect.top + 5; y < rect.bottom - 4; y += 4) {
			for (let x = rect.left + 5; x < rect.right - 4; x += 4) {
				const target = document.elementFromPoint(x, y);
				if (target !== button && !button.contains(target)) hits = false;
			}
		}
		return {id, inside: rect.left >= 0 && rect.top >= 0 && rect.right <= innerWidth && rect.bottom <= innerHeight, hits, rect: rect.toJSON()};
	})`);
	for (const target of targets) {
		check(target.id + " fully inside viewport " + JSON.stringify(target.rect), target.inside);
		check(target.id + " interior points hit the button", target.hits);
	}
	if (targets.some(target => !target.inside || !target.hits)) return "RESULT\n" + lines.join("\n") + "\nEND";
	await evaluate(`window.footerClicks=[];document.addEventListener('click', event => footerClicks.push({target:event.target.id, trusted:event.isTrusted}), true);
		setRound(work, 'product-review', 4); change();`);
	await click("#save");
	await until(`dirty && saveMode && !!document.querySelector('#saveBar .savebar')`);
	check("dirty footer save receives a trusted edge click", await evaluate(`footerClicks.some(event => event.target === 'save' && event.trusted)`));
	await sleep(450);
	await evaluate(`{
		const target = document.querySelector('[aria-label="保存到已有配置"]');
		target.value = JSON.stringify(['project', '面板']);
		target.dispatchEvent(new Event('change', {bubbles:true}));
	}`);
	await click(".save-existing button");
	await until(`!dirty && option('面板').configuration.roundLimits['product-review'] === 4`);
	check("save reloads the exact persisted draft", await evaluate(`work.roundLimits['product-review'] === 4 && JSON.stringify(baselineRev) === JSON.stringify(state.revisions)`));
	await click("#apply");
	await until(`document.querySelector('.closed')?.textContent.includes('已选择「面板」')`);
	check("selection receives a trusted edge click", await evaluate(`footerClicks.some(event => event.target === 'apply' && event.trusted)`));
	check("selection confirms the saved configuration", await evaluate(`document.querySelector('.closed').textContent.includes('已选择「面板」')`));
	return "RESULT\n" + lines.join("\n") + "\nEND";
};
