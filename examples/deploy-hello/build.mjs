// Writes altengine.json: the manifest, with every file pinned by the sha256 of its bytes.
// Run it after changing anything under app/:  node build.mjs
import { createHash } from "node:crypto";
import { readFileSync, readdirSync, statSync, writeFileSync } from "node:fs";
import { join, relative } from "node:path";

const here = new URL(".", import.meta.url).pathname;
const sha = (p) => createHash("sha256").update(readFileSync(join(here, p))).digest("hex");

function siteFiles(dir, root = dir, out = {}) {
  for (const name of readdirSync(dir).sort()) {
    const p = join(dir, name);
    if (statSync(p).isDirectory()) siteFiles(p, root, out);
    else {
      const bytes = readFileSync(p);
      out["/" + relative(root, p).split("\\").join("/")] = { hash: createHash("sha256").update(bytes).digest("hex"), size: bytes.length };
    }
  }
  return out;
}

const fn = (name, grants) => ({ module: { url: `./app/fns/${name}.mjs`, sha256: sha(`app/fns/${name}.mjs`) }, grants });

const manifest = {
  altengine: 2,
  name: "hello-world",
  title: "Hello, world",
  version: "1.0.0",
  description: "A static page, a mailbox that answers, a container service and a container job, each saying hello.",
  instances: {
    site: {
      service: "static",
      site: { base: "./app/site/", files: siteFiles(join(here, "app/site")) },
      runtimeConfig: { path: "/altengine.json", expose: ["fns"] },
    },
    fns: {
      service: "functions",
      env: { MAILBOX: "${mail}", CONTAINER: "${web}" },
      config: { corsOrigins: ["${site:origin}"] },
      functions: {
        info: fn("info", { "mailbox:${mail}": "read" }),
        onmail: fn("onmail", { "mailbox:${mail}": "write" }),
        container: fn("container", { "container:${web}": "write" }),
        job: fn("job", { "container:${web}": "write" }),
      },
    },
    mail: {
      service: "mailbox",
      addresses: ["hello"],
      initialConfig: {
        settings: { acceptMode: "registered", sendMode: "reply", retentionDays: 7 },
        routes: [{ match: { to: "hello" }, do: [{ function: "${fns}/onmail" }] }],
      },
    },
    web: {
      service: "container",
      config: { maxConcurrent: 1 },
      services: {
        hello: {
          image: "hashicorp/http-echo@sha256:fcb75f691c8b0414d670ae570240cbf95502cc18a9ba57e982ecac589760a186",
          cmd: ["-listen=:8080", "-text=Hello, world from a container service"],
          port: 8080,
          size: "small",
          sleep: "idle",
        },
      },
      jobImages: ["busybox@sha256:a7dbc319b1438115a207e11930dc4bb3e643dcb3ec0bdd694bb36cd8fad289ec"],
    },
  },
};

writeFileSync(join(here, "altengine.json"), JSON.stringify(manifest, null, 2) + "\n");
console.log("wrote altengine.json");
