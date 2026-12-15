import { launch } from "chrome-launcher";
import compression from "compression";
import lighthouse from "lighthouse";
import desktop from "lighthouse/core/config/desktop-config.js";
import { once } from "node:events";
import { appendFileSync, mkdirSync, writeFileSync } from "node:fs";
import { createServer } from "node:http";
import { basename, resolve } from "node:path";
import sirv from "sirv";

// Audit the checkout's compressed static output. Keep Lighthouse's standard
// device, storage reset and simulated throttling settings for every sample.
const [root, count, ...routes] = process.argv.slice(2);
const runs = Number(count);
if (!root || ![3, 5].includes(runs) || !routes.length) {
  throw new Error("Usage: node lighthouse.mjs <build-directory> <3|5> / [routes...]");
}
// Lighthouse 13.8 includes agentic-browsing in both built-in presets.
// It rounds category scores to two decimals before returning the LHR.
const categories = ["performance", "accessibility", "best-practices", "seo", "agentic-browsing"];
const reportDir = resolve("lighthouse-reports", basename(resolve(root)));
mkdirSync(reportDir, { recursive: true });
const compress = compression();
const serve = sirv(resolve(root), { extensions: ["html"] });
const server = createServer((req, res) => compress(req, res, () => serve(req, res)));
function log(line) {
  console.log(line);
  if (process.env.GITHUB_STEP_SUMMARY) {
    appendFileSync(process.env.GITHUB_STEP_SUMMARY, line + "\n");
  }
}

async function audit(chrome, route, device) {
  const url = "http://127.0.0.1:" + server.address().port + route;
  const scores = [];
  for (let i = 1; i <= runs; i++) {
    const { lhr } = await lighthouse(
      url,
      { port: chrome.port, output: "json", logLevel: "error", disableFullPageScreenshot: true },
      device === "desktop" ? desktop : undefined,
    );
    const name = (route === "/" ? "home" : encodeURIComponent(route)) + "-" + device;
    writeFileSync(resolve(reportDir, name + "-" + i + ".json"), JSON.stringify(lhr));
    if (
      lhr.runtimeError ||
      lhr.finalUrl !== url ||
      lhr.audits["http-status-code"]?.score !== 1 ||
      lhr.configSettings.formFactor !== device
    ) {
      throw new Error(lhr.runtimeError?.message || "Invalid navigation or device for " + url);
    }
    const row = categories.map((key) => lhr.categories[key]?.score);
    if (!row.every(Number.isFinite)) throw new Error("Missing category for " + route);
    scores.push(row);
    const issues = Object.values(lhr.audits)
      .filter((audit) => audit.score !== null && audit.score < 1)
      .map((audit) => audit.id);
    console.log(name, i, row, issues.join(", "));
  }
  const medians = categories.map((_, col) => {
    const values = scores.map((row) => row[col]).sort((a, b) => a - b);
    return values[Math.floor(runs / 2)];
  });
  const cells = medians.map((score, col) => {
    const samples = scores.map((row) => Math.round(row[col] * 100)).join(", ");
    return "**" + Math.round(score * 100) + "** (" + samples + ")";
  });
  log("| " + route + " | " + device + " | " + cells.join(" | ") + " |");
  if (medians.some((score) => score !== 1)) process.exitCode = 1;
}

let chrome;
try {
  server.listen(0, "127.0.0.1");
  await once(server, "listening");
  chrome = await launch({
    chromeFlags: ["--headless=new", "--no-first-run", "--disable-dev-shm-usage"],
  });
  log("\n### Lighthouse on " + root + " · required median 100 (individual runs in parentheses)\n");
  log("| Route | Device | " + categories.join(" | ") + " |");
  log("|---|---|" + "---|".repeat(categories.length));
  for (const route of routes) {
    for (const device of ["mobile", "desktop"]) await audit(chrome, route, device);
  }
} finally {
  server.close();
  await chrome?.kill();
}
