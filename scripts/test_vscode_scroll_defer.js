"use strict";

// Checks the scroll-defer block in editors/vscode/chatView.js: a naive
// scrollTop write per appended message forces a layout per message;
// scheduleScroll coalesces them into one deferred scroll per macrotask.
// The block sits inside the webview template literal, so the same
// invariant as the pending-sends block applies: no backslashes, no
// backticks, no ${ (an interpolation would break the template).
// Run: node scripts/test_vscode_scroll_defer.js
const fs = require("node:fs");
const path = require("node:path");
const vm = require("node:vm");

const source = fs.readFileSync(path.join(__dirname, "..", "editors", "vscode", "chatView.js"), "utf8");
const begin = source.indexOf("// scroll-defer:begin");
const end = source.indexOf("// scroll-defer:end");
if (begin < 0 || end < begin) {
    console.error("scroll-defer markers not found in chatView.js");
    process.exit(1);
}
const block = source.slice(begin, end);
if (block.includes("\\") || block.includes("`") || block.includes("${")) {
    console.error("scroll-defer block must not use backslashes, backticks or ${ (it sits in a template literal)");
    process.exit(1);
}

let failed = 0;
const check = (name, ok) => {
    console.log((ok ? "PASS" : "FAIL") + ": " + name);
    if (!ok) failed++;
};

function fresh() {
    const scroller = { __scrollTop: 0, scrollHeight: 42, writes: 0 };
    Object.defineProperty(scroller, "scrollTop", {
        get() { return scroller.__scrollTop; },
        set(v) { scroller.writes++; scroller.__scrollTop = v; },
        configurable: true,
    });
    const timeouts = [];
    const ctx = {
        log: scroller,
        setTimeout: (fn) => { timeouts.push(fn); return timeouts.length; },
    };
    const scheduleScroll = vm.runInNewContext(block + "\nscheduleScroll;", ctx);
    return { scheduleScroll, timeouts, scroller };
}

// 1) A burst of calls coalesces into ONE deferred write.
{
    const { scheduleScroll, timeouts, scroller } = fresh();
    scheduleScroll();
    scheduleScroll();
    scheduleScroll();
    check("burst coalesces into a single deferred scroll", timeouts.length === 1);
    timeouts[0]();
    check("queued callback issues exactly one real scroll write", scroller.writes === 1 && scroller.__scrollTop === 42);
}

// 2) After the deferred scroll ran, the next call (e.g. the next token
//    frame) schedules another scroll.
{
    const { scheduleScroll, timeouts, scroller } = fresh();
    scheduleScroll();
    timeouts[0]();
    check("post-flush scroll counts once", scroller.writes === 1);
    scheduleScroll();
    check("the next frame schedules its own scroll", timeouts.length === 2);
    timeouts[1]();
    check("the next frame's scroll lands", scroller.writes === 2 && scroller.__scrollTop === 42);
}

// 3) A burst after a flush does not re-fire the already-consumed callback.
{
    const { scheduleScroll, timeouts, scroller } = fresh();
    scheduleScroll();
    timeouts[0]();
    scheduleScroll();
    scheduleScroll();
    check("re-burst after flush coalesces again", timeouts.length === 2);
    timeouts[1]();
    check("re-burst's write lands", scroller.writes === 2);
}

if (failed === 0) {
    console.log("\nAll scroll-defer checks passed.");
    process.exit(0);
}
console.error("\n" + failed + " check(s) failed.");
process.exit(1);
