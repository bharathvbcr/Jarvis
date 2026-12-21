import assert from "node:assert/strict";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";

import { loadStackManifest, renderStackDocsForRoot, runStackDocsCli } from "./gen-docs.mjs";

const REPO_ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");

test("committed Jarvis docs match vendored stack manifest deterministically", () => {
  const manifest = loadStackManifest(REPO_ROOT);
  assert.equal(manifest.schemas.workbench_schema, 19);
  assert.equal(manifest.schemas.min_reader_schema_version, 30);
  assert.equal(manifest.schemas.host_contract_version, 3);

  const res = renderStackDocsForRoot({ root: REPO_ROOT, repoName: "Jarvis" });
  assert.deepEqual(res.missingMarkers, []);
  assert.deepEqual(res.claimIssues, []);
  for (const item of res.results) {
    assert.equal(item.changed, false, `${item.relPath} drifted from vendored stack manifest`);
  }
});

test("Jarvis --check fails when false Manvi go.mod replace claim is reintroduced", () => {
  const tmp = fs.mkdtempSync(path.join(os.tmpdir(), "jarvis-stack-docs-"));
  try {
    for (const rel of [
      "protocols/release-train/v1.json",
      "protocols/schema-versions/v1.json",
      "README.md",
    ]) {
      const dst = path.join(tmp, rel);
      fs.mkdirSync(path.dirname(dst), { recursive: true });
      fs.copyFileSync(path.join(REPO_ROOT, rel), dst);
    }
    const readmePath = path.join(tmp, "README.md");
    fs.appendFileSync(readmePath, "\nManvi's `go.mod` replaces DevCouncil and gusset.\n", "utf8");
    assert.equal(runStackDocsCli(["--check", "--repo", "Jarvis", "--root", tmp]), 1);
  } finally {
    fs.rmSync(tmp, { recursive: true, force: true });
  }
});
