import { test, expect } from "@playwright/test";
import { spawn, execFileSync, type ChildProcess } from "node:child_process";
import fs from "node:fs";
import http from "node:http";
import os from "node:os";
import path from "node:path";

// ADR-0096 § Verification, done-when item 1 — the local profile proven end to
// end: `communication local <dir1> <dir2>` boots its own PostgreSQL with nothing
// installed (no Docker, no system Postgres, no nono), prints one honest line per
// folder and a one-use sign-in link, signs a real browser in, lists discovered
// agents truthfully against `communication doctor --agents --json` run under the
// SAME fresh HOME, binds both folders to the Local project's Repositories, runs
// one real Pi turn that edits a file in place under the `os_user` policy, leaves
// no child process behind on Ctrl-C, and answers the same rows after a restart.
//
// GATE: this suite is opt-in on purpose — COMMUNICATION_E2E_LOCAL=1. It is NOT
// registered in CI: `e2e/playwright.config.ts` carries
// `testIgnore: /local-profile\.spec\.ts/`, and CI runs that config. The local
// profile needs things a CI runner must not give a test — a release-built
// `communication` binary (COMMS_BIN), a writable HOME that is not the runner's,
// the `pi` binary plus its `pi-acp` ACP adapter on PATH, network for the
// ~40 MB PostgreSQL bundle download, and a model credential file. It is run by
// the separate project file `e2e/playwright.local.config.ts`
// (`pnpm --dir e2e exec playwright test -c playwright.local.config.ts`), which
// no workflow invokes; ADR-0096's Verification section records the observed
// run instead of a prefilled PASS.
//
// Run manually:
//   COMMS_BIN=.../communication \
//   COMMS_PI_API_KEY_FILE=.../llm-api-key \
//   COMMUNICATION_E2E_LOCAL=1 \
//   pnpm --dir e2e exec playwright test -c playwright.local.config.ts

const GATED = process.env.COMMUNICATION_E2E_LOCAL === "1";
const BIN = process.env.COMMS_BIN ?? "";
const PI_BIN = process.env.COMMS_PI_BIN ?? "pi";
const PI_ACP_BIN = process.env.COMMS_PI_ACP_BIN ?? "pi-acp";
const PI_KEY_FILE = process.env.COMMS_PI_API_KEY_FILE ?? "";
const PI_BASE_URL =
  process.env.COMMS_PI_BASE_URL ?? "https://llm-collective.e-gineering.com/v1";
const PI_MODEL = process.env.COMMS_PI_MODEL ?? "david-birks/qwen3-8-flash-next";

// The whole suite is one serial chain: it owns one port, one data dir and one
// process tree, and step 4 restarts that same tree.
test.describe.serial("local profile (ADR-0096 done-when 1)", () => {
  test.skip(!GATED, "opt-in suite: set COMMUNICATION_E2E_LOCAL=1 (see the header)");
  test.describe.configure({ timeout: 20 * 60_000 });

  let root: string;
  let home: string;
  let dataDir: string;
  let dir1: string;
  let dir2: string;
  let notesPath: string;
  let port: number;
  let proc: ChildProcess | undefined;
  let cookie = "";
  let csrf = "";
  let projectId = "";
  let profileId = "";
  let conversationId = "";

  /** Start the instance and resolve once it printed its sign-in link. */
  function start(folders: string[], outFile: string): Promise<void> {
    return new Promise((resolve, reject) => {
      const out = fs.openSync(path.join(root, outFile), "a");
      proc = spawn(BIN, ["local", "--data-dir", dataDir, "--no-open", "--port", String(port), ...folders], {
        cwd: root,
        env: {
          // A fresh HOME: no user dotfiles, no ambient provider login.
          HOME: home,
          PATH: `${path.dirname(PI_ACP_BIN)}:${path.dirname(PI_BIN)}:${process.env.PATH}`,
          // The lab's pi configuration channel (compose.m4-llm.yml): the key by
          // FILE, the endpoint and model by name. Never the value in an env dump.
          COMMUNICATION_PI_API_KEY_FILE: PI_KEY_FILE,
          COMMUNICATION_PI_BASE_URL: PI_BASE_URL,
          COMMUNICATION_PI_MODEL: PI_MODEL,
        },
        stdio: ["ignore", out, out],
        detached: false,
      });
      proc.once("error", reject);
      const deadline = Date.now() + 10 * 60_000;
      const poll = setInterval(() => {
        const text = fs.readFileSync(path.join(root, outFile), "utf8");
        if (text.includes("Sign in: ")) {
          clearInterval(poll);
          fs.closeSync(out);
          resolve();
          return;
        }
        if (proc && proc.exitCode !== null) {
          clearInterval(poll);
          fs.closeSync(out);
          reject(new Error(`communication local exited early (${proc.exitCode}): ${text}`));
          return;
        }
        if (Date.now() > deadline) {
          clearInterval(poll);
          fs.closeSync(out);
          reject(new Error(`communication local never became ready; saw: ${text}`));
        }
      }, 1000);
    });
  }

  function out(f: string): string {
    return fs.readFileSync(path.join(root, f), "utf8");
  }

  function signInLink(file: string): string {
    const m = out(file).match(/Sign in: (http:\/\/127\.0\.0\.1:\d+\/auth\/local\?secret=[^\s]+)/);
    if (!m) throw new Error(`no sign-in link in ${file}: ${out(file)}`);
    return m[1];
  }

  /** One API call with the session cookie this test earned. */
  function api(
    method: string,
    urlPath: string,
    body?: unknown,
    withCsrf = true,
  ): Promise<{ status: number; json: any; headers: http.IncomingHttpHeaders }> {
    return new Promise((resolve, reject) => {
      const payload = body === undefined ? undefined : JSON.stringify(body);
      const req = http.request(
        {
          host: "127.0.0.1",
          port,
          path: urlPath,
          method,
          headers: {
            ...(payload ? { "Content-Type": "application/json", "Content-Length": Buffer.byteLength(payload) } : {}),
            ...(withCsrf && csrf ? { "X-CSRF-Token": csrf } : {}),
            ...(cookie ? { Cookie: cookie } : {}),
            Origin: `http://127.0.0.1:${port}`,
          },
        },
        (res) => {
          let raw = "";
          res.on("data", (d) => (raw += d));
          res.on("end", () => {
            let json: any = undefined;
            try {
              json = raw ? JSON.parse(raw) : undefined;
            } catch {
              /* a redirect body is not JSON; callers read status */
            }
            resolve({ status: res.statusCode ?? 0, json, headers: res.headers });
          });
        },
      );
      req.on("error", reject);
      if (payload) req.write(payload);
      req.end();
    });
  }

  /** Redeem a one-use link and keep the session cookie out of it. */
  async function redeem(link: string): Promise<void> {
    const res = await api("GET", new URL(link).pathname + new URL(link).search, undefined, false);
    expect(res.status, "the sign-in link answers a redirect").toBe(302);
    const setCookie = res.headers["set-cookie"];
    expect(setCookie, "the sign-in link sets a session cookie").toBeTruthy();
    cookie = (setCookie as string[]).map((c) => c.split(";")[0]).join("; ");
  }

  /**
   * Read one conversation's event stream (SSE) to EOF or a bound. The stream is
   * durable-replay, so this returns the whole transcript rather than only what
   * is live: it is how the test reads the notices the UI would render.
   */
  function readEventStream(id: string, ms = 20_000): Promise<string> {
    return new Promise((resolve) => {
      let acc = "";
      const req = http.request(
        { host: "127.0.0.1", port, path: `/api/v1/conversations/${id}/events`, method: "GET", headers: { Cookie: cookie } },
        (res) => {
          res.setEncoding("utf8");
          res.on("data", (d) => (acc += d));
          res.on("end", () => resolve(acc));
        },
      );
      req.on("error", () => resolve(acc));
      setTimeout(() => {
        req.destroy();
        resolve(acc);
      }, ms);
      req.end();
    });
  }

  /** Poll the event stream until the arm's own stop condition, then return it. */
  async function waitForEvent(id: string, needle: string, ms: number): Promise<string> {
    const deadline = Date.now() + ms;
    for (;;) {
      const raw = await readEventStream(id, 10_000);
      if (raw.includes(needle)) return raw;
      if (Date.now() > deadline) throw new Error(`${needle} never appeared for ${id}`);
      await new Promise((r) => setTimeout(r, 5000));
    }
  }

  test.beforeAll(async () => {
    root = fs.mkdtempSync(path.join(os.tmpdir(), "comms-local-e2e-"));
    // The data dir must NOT sit under /tmp: internal/artifacts.RejectTempRoot
    // (ADR-0019 P9) refuses an artifacts root there, and the local profile
    // derives it from the data dir — `communication local` exits 2. Observed
    // literally on the first run of this suite. The bound folders stay wherever
    // they are (in place, which is the whole point), so the temp tree is fine
    // for those. Override the base with COMMS_LOCAL_E2E_DATA_BASE.
    const dataBase =
      process.env.COMMS_LOCAL_E2E_DATA_BASE ??
      path.join(os.homedir(), ".cache", "pi-orch", "communication", "scratch");
    home = path.join(root, "fresh-home");
    dataDir = path.join(dataBase, `local-e2e-data-${process.pid}`);
    fs.mkdirSync(home, { recursive: true });
    fs.mkdirSync(dataDir, { recursive: true });

    // A fresh HOME has no pi login at all, and ADR-0096 § 2.1 deliberately does
    // NOT write provider config into an `os_user` agent's home — that file is the
    // person's, exactly as a terminal launch would read it. So the suite stages
    // what a person's own `~/.pi/agent` would hold: the SAME provider block the
    // launcher registry renders (internal/agent/acp/launchers.go's apiModelsJSON +
    // the ADR-0069 default pin), with the key by `$OPENAI_API_KEY` interpolation
    // only. The value reaches the child through the launch environment (ADR-0040),
    // never this file.
    const piAgentDir = path.join(home, ".pi", "agent");
    fs.mkdirSync(piAgentDir, { recursive: true, mode: 0o700 });
    fs.writeFileSync(
      path.join(piAgentDir, "models.json"),
      JSON.stringify(
        {
          providers: {
            "pi-collective": {
              name: "Pi Collective",
              baseUrl: PI_BASE_URL,
              api: "openai-completions",
              apiKey: "$OPENAI_API_KEY",
              models: [{ id: PI_MODEL }],
            },
          },
        },
        null,
        2,
      ),
    );
    fs.writeFileSync(
      path.join(piAgentDir, "settings.json"),
      JSON.stringify({ defaultProvider: "pi-collective", defaultModel: PI_MODEL }, null, 2),
    );

    port = await new Promise<number>((resolve, reject) => {
      const srv = http.createServer();
      srv.listen(0, "127.0.0.1", () => {
        const a = srv.address();
        if (a && typeof a === "object") {
          port = a.port;
          srv.close(() => resolve(a.port));
        } else reject(new Error("no free port"));
      });
      srv.on("error", reject);
    });

    // dir1: a git repo with one committed file. dir2: a plain folder with notes.md.
    dir1 = path.join(root, "dir1");
    dir2 = path.join(root, "dir2");
    fs.mkdirSync(dir1, { recursive: true });
    fs.mkdirSync(dir2, { recursive: true });
    fs.writeFileSync(path.join(dir1, "README.md"), "hello from dir1\n");
    execFileSync("git", ["init", "-q", "."], { cwd: dir1 });
    execFileSync("git", ["config", "user.email", "e2e@example.invalid"], { cwd: dir1 });
    execFileSync("git", ["config", "user.name", "Local E2E"], { cwd: dir1 });
    execFileSync("git", ["add", "README.md"], { cwd: dir1 });
    execFileSync("git", ["-c", "commit.gpgsign=false", "commit", "-q", "-m", "initial commit"], { cwd: dir1 });
    notesPath = path.join(dir2, "notes.md");
    fs.writeFileSync(notesPath, "# Notes\n\nthis is dir2 notes\n");
  });

  test.afterAll(async () => {
    if (proc && proc.exitCode === null) {
      proc.kill("SIGINT");
      await new Promise<void>((resolve) => {
        const t = setInterval(() => {
          if (!proc || proc.exitCode !== null) {
            clearInterval(t);
            resolve();
          }
        }, 500);
        setTimeout(() => {
          clearInterval(t);
          resolve();
        }, 60_000);
      });
    }
    if (dataDir) fs.rmSync(dataDir, { recursive: true, force: true });
  });

  test("1: one command, two folders, two honest lines and one sign-in link", async () => {
    await start([dir1, dir2], "start1.log");
    const text = out("start1.log");
    // "Folder ready" twice, naming the directory the row binds.
    expect(text).toContain(`Folder ready: dir1 (${dir1})`);
    expect(text).toContain(`Folder ready: dir2 (${dir2})`);
    expect(text.match(/Folder ready:/g)).toHaveLength(2);
    // --no-open honoured: a link on stdout, no browser claim.
    expect(text).toMatch(/Sign in: http:\/\/127\.0\.0\.1:\d+\/auth\/local\?secret=/);
    // The port we asked for is the port that answered.
    expect(text).toContain(`Communication is running at http://127.0.0.1:${port}`);
  });

  test("2: the browser signs in, and the agents card is truthful", async () => {
    await redeem(signInLink("start1.log"));
    const me = await api("GET", "/api/v1/me");
    expect(me.status).toBe(200);
    expect(me.json.is_org_admin, "the one local principal is an org admin").toBe(true);
    csrf = me.json.csrf_token;

    // What the card claims, and what the same binary says about the same HOME.
    // GET /api/v1/local/agents is the Home card's own source.
    const agents = await api("GET", "/api/v1/local/agents");
    expect(agents.status).toBe(200);
    const doctorRaw = execFileSync(BIN, ["doctor", "--agents", "--json"], {
      env: {
        ...process.env,
        HOME: home,
        PATH: `${path.dirname(PI_ACP_BIN)}:${path.dirname(PI_BIN)}:${process.env.PATH}`,
      },
      maxBuffer: 8 * 1024 * 1024,
    }).toString();
    const doctor = JSON.parse(doctorRaw).agents as Array<{ id: string; state: string }>;
    const seen = new Map<string, string>(agents.json.agents.map((a: any) => [a.id, a.state]));
    for (const row of doctor) {
      expect(seen.get(row.id), `Home's card row for ${row.id}`).toBe(row.state);
    }
    expect(doctor.find((r) => r.id === "pi")?.state, "pi is discovered on this box").toBe("acp_ok");

    const projects = await api("GET", "/api/v1/projects");
    expect(projects.json.items).toHaveLength(1);
    projectId = projects.json.items[0].id;

    // Both folders are the project's repositories, bound in place.
    const repos = await api("GET", `/api/v1/projects/${projectId}/repos`);
    const names = repos.json.items.map((r: any) => r.name).sort();
    expect(names).toEqual(["dir1", "dir2"]);
    for (const r of repos.json.items) {
      expect(r.execution_policy, `${r.name} carries the policy the bind recorded`).toBe("os_user");
      expect([dir1, dir2], `${r.name} binds the folder itself, no clone`).toContain(r.path);
    }
  });

  test("3: a real Pi turn edits the file in place, and the transcript says so", async () => {
    const created = await api("POST", "/api/v1/agent-profiles", { name: "Runs as your OS user", launcher_id: "pi" });
    expect(created.status).toBe(201);
    profileId = created.json.id;
    // pi has no verified prompting mode, so the local deployment resolves the
    // pair itself: ADR-0096 § 2.4's `os_user`, not a team autonomous mode.
    expect(created.json.permission_mode).toBe("os_user");

    const before = fs.readFileSync(notesPath, "utf8");
    expect(before).not.toContain("edited by pi");

    const conv = await api("POST", `/api/v1/projects/${projectId}/conversations`, {
      agent_profile_id: profileId,
      title: "Edit notes.md",
      repository: "dir2",
      prompt: "Append exactly this line to the end of the file notes.md in your working directory: edited by pi",
    });
    expect(conv.status).toBe(201);
    conversationId = conv.json.id;

    // Wait for the turn to finish, then read the disk — done is observed.
    const completed = await waitForEvent(conversationId, "conversation.turn.completed", 12 * 60_000);
    expect(completed).toContain("conversation.turn.completed");
    const after = fs.readFileSync(notesPath, "utf8");
    expect(after, "the file on disk carries the line the agent wrote").toContain("edited by pi");
    expect(after.startsWith(before), "the turn appended rather than replaced").toBe(true);

    // The transcript states the enforcement as it really was (ADR-0096 § 2.5):
    // the os_user notice naming the folder, and the folder's state notes.
    const events = await readEventStream(conversationId);
    expect(events).toContain("Runs as your OS user — no sandbox");
    expect(events).toContain(dir2);
    expect(events).toContain("local folder");
    expect(events).toContain("conversation.turn.completed");

    // A follow-up turn in the same chat works (the session is live).
    const follow = await api("POST", `/api/v1/conversations/${conversationId}/messages`, {
      prompt: "What is the last line of notes.md right now? Answer with just that line.",
    });
    expect(follow.status).toBe(202);
  });

  test("4: Ctrl-C leaves nothing behind; a restart keeps the history", async () => {
    const before = execFileSync("ps", ["-eo", "pid=,args="]).toString();
    const ours = before.split("\n").filter((l) => l.includes(dataDir) || l.includes(home));
    expect(ours.length, "our tree is running before the signal").toBeGreaterThan(0);

    proc?.kill("SIGINT");
    const exitDeadline = Date.now() + 90_000;
    while (proc && proc.exitCode === null && Date.now() < exitDeadline) {
      await new Promise((r) => setTimeout(r, 1000));
    }
    expect(proc?.exitCode, "Ctrl-C exits the command").not.toBeNull();

    // No postmaster, no adapter, no pi child of ours survives.
    const after = execFileSync("ps", ["-eo", "pid=,args="]).toString();
    for (const line of after.split("\n")) {
      for (const marker of [dataDir, home]) {
        if (line.includes(marker) && !line.includes("ps -eo")) {
          throw new Error(`survivor after Ctrl-C: ${line.trim()}`);
        }
      }
    }

    // Restart against the same data dir: the chat and its turns are there.
    await start([dir1, dir2], "start2.log");
    await redeem(signInLink("start2.log"));
    const me = await api("GET", "/api/v1/me");
    csrf = me.json.csrf_token;

    const list = await api("GET", "/api/v1/conversations");
    const ids = list.json.items.map((c: any) => c.id);
    expect(ids, "the edited chat survived the restart").toContain(conversationId);

    const repos = await api("GET", `/api/v1/projects/${projectId}/repos`);
    expect(repos.json.items.map((r: any) => r.name).sort()).toEqual(["dir1", "dir2"]);
    // Re-running with the same folders reused the bindings, so still two lines.
    expect(out("start2.log").match(/Folder ready:/g)).toHaveLength(2);
    // The file the agent wrote is still the file on disk, not a copy.
    expect(fs.readFileSync(notesPath, "utf8")).toContain("edited by pi");
  });
});
