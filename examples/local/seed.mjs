#!/usr/bin/env node
import { execFileSync } from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import zlib from "node:zlib";
import { fileURLToPath } from "node:url";

const here = path.dirname(fileURLToPath(import.meta.url));
const repoRoot = path.resolve(here, "..", "..");
const sitesDir = path.join(here, "sites");
const localDir = path.join(repoRoot, ".local");
const configTemplate = path.join(here, "config.template.json");
const configOutput = path.join(localDir, "config.json");
const metaFile = path.join(localDir, "demo.json");
const deleteMode = process.argv.includes("--delete");

function loadDotEnv(file) {
  const out = {};
  if (!fs.existsSync(file)) return out;
  for (const rawLine of fs.readFileSync(file, "utf8").split(/\r?\n/)) {
    const line = rawLine.trim();
    if (!line || line.startsWith("#")) continue;
    const idx = line.indexOf("=");
    if (idx < 1) continue;
    const key = line.slice(0, idx).trim();
    let value = line.slice(idx + 1).trim();
    if (
      (value.startsWith('"') && value.endsWith('"')) ||
      (value.startsWith("'") && value.endsWith("'"))
    ) {
      value = value.slice(1, -1);
    }
    out[key] = value;
  }
  return out;
}

const dotEnv = loadDotEnv(path.join(repoRoot, ".env"));
function envValue(...keys) {
  for (const key of keys) {
    if (process.env[key]) return process.env[key];
    if (dotEnv[key]) return dotEnv[key];
  }
  return "";
}

let meta = {};
try {
  meta = JSON.parse(fs.readFileSync(metaFile, "utf8"));
} catch {
  meta = {};
}

const endpoint = envValue("KHEYA_R2_ENDPOINT", "R2_ENDPOINT");
const accessKey = envValue("R2_ACCESS_KEY", "R2_ACCESS_KEY_ID", "AWS_ACCESS_KEY_ID");
const secretKey = envValue("R2_ACCESS_SECRET", "R2_SECRET_ACCESS_KEY", "AWS_SECRET_ACCESS_KEY");
const bucket = process.env.KHEYA_DEMO_BUCKET || meta.bucket || "kheya-local-demo";
const demoPrefix = (process.env.KHEYA_DEMO_PREFIX || meta.prefix || "sites").replace(/^\/+|\/+$/g, "");
if (!demoPrefix || demoPrefix.includes("..")) throw new Error("KHEYA_DEMO_PREFIX must be a non-empty key prefix without '..'");

if (!endpoint) throw new Error("R2_ENDPOINT is required (set it in .env)");
if (!accessKey || !secretKey) throw new Error("R2_ACCESS_KEY and R2_ACCESS_SECRET are required (set them in .env)");

const awsEnv = {
  ...process.env,
  AWS_ACCESS_KEY_ID: accessKey,
  AWS_SECRET_ACCESS_KEY: secretKey,
  AWS_DEFAULT_REGION: "auto",
  AWS_ENDPOINT_URL: endpoint,
  AWS_EC2_METADATA_DISABLED: "true",
  AWS_REQUEST_CHECKSUM_CALCULATION: "when_required",
  AWS_RESPONSE_CHECKSUM_VALIDATION: "when_required",
};

function aws(args, { allowFail = false } = {}) {
  try {
    const stdout = execFileSync("aws", args, {
      env: awsEnv,
      encoding: "utf8",
      stdio: ["ignore", "pipe", "pipe"],
    });
    return { ok: true, stdout: stdout.trim(), stderr: "" };
  } catch (err) {
    const stdout = String(err.stdout || "").trim();
    const stderr = String(err.stderr || err.message || "").trim();
    if (allowFail) return { ok: false, stdout, stderr };
    throw new Error(`aws ${args[0]} failed: ${stderr || stdout}`);
  }
}

function ensureBucket() {
  const head = aws(["s3api", "head-bucket", "--bucket", bucket], { allowFail: true });
  if (head.ok) {
    const createdBySeed = meta.bucket === bucket && meta.created === true;
    console.log(`using existing bucket ${bucket}`);
    return createdBySeed;
  }
  const created = aws(["s3api", "create-bucket", "--bucket", bucket], { allowFail: true });
  if (!created.ok) {
    const check = aws(["s3api", "head-bucket", "--bucket", bucket], { allowFail: true });
    if (!check.ok) {
      throw new Error(`create bucket ${bucket} failed (or set KHEYA_DEMO_BUCKET to a bucket you can access): ${created.stderr || created.stdout}`);
    }
    return false;
  }
  console.log(`created bucket ${bucket}`);
  return true;
}

const contentTypes = {
  ".html": "text/html; charset=utf-8",
  ".css": "text/css; charset=utf-8",
  ".js": "text/javascript; charset=utf-8",
  ".json": "application/json",
  ".svg": "image/svg+xml",
  ".txt": "text/plain; charset=utf-8",
  ".xml": "application/xml",
  ".png": "image/png",
  ".jpg": "image/jpeg",
  ".jpeg": "image/jpeg",
  ".webp": "image/webp",
  ".ico": "image/x-icon",
};
const compressible = new Set([".html", ".css", ".js", ".json", ".svg", ".xml"]);

function contentTypeFor(file) {
  return contentTypes[path.extname(file).toLowerCase()] || "application/octet-stream";
}

function walk(dir, base = dir) {
  const entries = [];
  for (const entry of fs.readdirSync(dir, { withFileTypes: true }).sort((a, b) => a.name.localeCompare(b.name))) {
    if (entry.name.startsWith(".")) continue;
    const full = path.join(dir, entry.name);
    if (entry.isDirectory()) {
      entries.push(...walk(full, base));
    } else if (entry.isFile()) {
      entries.push({ full, rel: path.relative(base, full).split(path.sep).join("/") });
    }
  }
  return entries;
}

function putObject(key, bodyPath, contentType) {
  aws([
    "s3api", "put-object",
    "--bucket", bucket,
    "--key", key,
    "--body", bodyPath,
    "--content-type", contentType,
  ]);
}

function seed() {
  const createdBucket = ensureBucket();
  const tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), "kheya-seed-"));
  let uploaded = 0;
  try {
    for (const siteEntry of fs.readdirSync(sitesDir, { withFileTypes: true }).sort((a, b) => a.name.localeCompare(b.name))) {
      if (!siteEntry.isDirectory() || siteEntry.name.startsWith(".")) continue;
      const siteRoot = path.join(sitesDir, siteEntry.name);
      for (const file of walk(siteRoot)) {
        const key = `${demoPrefix}/${siteEntry.name}/${file.rel}`;
        const contentType = contentTypeFor(file.full);
        const ext = path.extname(file.full).toLowerCase();
        putObject(key, file.full, contentType);
        uploaded++;
        if (compressible.has(ext)) {
          const base = path.join(tmpDir, `${uploaded}-${path.basename(file.full)}`);
          const gzPath = `${base}.gz`;
          const brPath = `${base}.br`;
          fs.writeFileSync(gzPath, zlib.gzipSync(fs.readFileSync(file.full), { level: 9 }));
          fs.writeFileSync(brPath, zlib.brotliCompressSync(fs.readFileSync(file.full)));
          putObject(`${key}.gz`, gzPath, contentType);
          putObject(`${key}.br`, brPath, contentType);
          uploaded += 2;
        }
      }
      console.log(`seeded site ${siteEntry.name} -> ${demoPrefix}/${siteEntry.name}/`);
    }
  } finally {
    fs.rmSync(tmpDir, { recursive: true, force: true });
  }
  fs.mkdirSync(localDir, { recursive: true });
  const config = fs
    .readFileSync(configTemplate, "utf8")
    .replaceAll("__R2_ENDPOINT__", endpoint)
    .replaceAll("__BUCKET__", bucket)
    .replaceAll("__PREFIX__", demoPrefix);
  fs.writeFileSync(configOutput, config);
  fs.writeFileSync(metaFile, JSON.stringify({ bucket, prefix: demoPrefix, created: createdBucket }, null, 2) + "\n");
  console.log(`uploaded ${uploaded} objects to ${bucket} under ${demoPrefix}/`);
  console.log(`wrote ${path.relative(repoRoot, configOutput)}`);
  console.log("hosts line (append to /etc/hosts with sudo):");
  console.log("127.0.0.1 abc.local bbc.local k.local www.k.local secure.local");
  console.log("run: ./bin/kheya -config .local/config.json");
  console.log("open: http://abc.local:8080  http://bbc.local:8080  http://k.local:8080  http://www.k.local:8080");
}

function cleanup() {
  const prefix = `${demoPrefix}/`;
  const listed = aws(
    ["s3api", "list-objects-v2", "--bucket", bucket, "--prefix", prefix, "--query", "Contents[].Key", "--output", "text"],
    { allowFail: true },
  );
  if (!listed.ok) {
    console.log(`bucket ${bucket} not found or unreadable; nothing to delete`);
    return;
  }
  const keys = listed.stdout.split(/\s+/).filter((key) => key && key !== "None");
  for (const key of keys) {
    aws(["s3api", "delete-object", "--bucket", bucket, "--key", key]);
  }
  if (keys.length) console.log(`deleted ${keys.length} objects under ${prefix}`);
  const createdBySeed = meta.bucket === bucket && meta.created === true;
  if (!createdBySeed) {
    console.log(`kept bucket ${bucket} (not created by this seed script)`);
    return;
  }
  const remaining = aws(
    ["s3api", "list-objects-v2", "--bucket", bucket, "--max-keys", "1", "--query", "KeyCount", "--output", "text"],
    { allowFail: true },
  );
  if (remaining.ok && remaining.stdout.trim() !== "0") {
    console.log(`kept bucket ${bucket} because it still contains other objects`);
    return;
  }
  for (let attempt = 1; attempt <= 5; attempt++) {
    const del = aws(["s3api", "delete-bucket", "--bucket", bucket], { allowFail: true });
    if (del.ok) {
      console.log(`deleted bucket ${bucket}`);
      return;
    }
    if (attempt === 5) throw new Error(`delete bucket ${bucket} failed: ${del.stderr || del.stdout}`);
    Atomics.wait(new Int32Array(new SharedArrayBuffer(4)), 0, 0, 1000);
  }
}

if (deleteMode) {
  cleanup();
} else {
  seed();
}
