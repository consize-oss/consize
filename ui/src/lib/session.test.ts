import { afterEach, describe, it, mock } from "node:test";
import assert from "node:assert/strict";
import { z } from "zod";
import { apiCommand, apiGet, apiSend, ApiError, onSessionEnded } from "./api-client";
import { can, redirectFor, safeReturnPath, sessionState, type Session, type SignInStatus } from "./session";

afterEach(() => {
  mock.restoreAll();
  delete (globalThis as { document?: unknown }).document;
});

const status = (over: Partial<SignInStatus> = {}) => ({ setup_required: false, ...over }) as SignInStatus;
const session = (over: Partial<Session> = {}): Session =>
  ({ state: "active", kind: "user", permissions: ["read"], ...over });
const failed = (code: number, reason?: string) =>
  new ApiError(code, reason ? { title: reason, status: code, code: reason } : undefined);

describe("session state", () => {
  it("names every state", () => {
    assert.equal(sessionState(status({ setup_required: true }), failed(401)), "setup_required");
    assert.equal(sessionState(status(), failed(401, "not_signed_in")), "signed_out");
    assert.equal(sessionState(status(), session({ state: "mfa_required" })), "mfa_challenge");
    assert.equal(sessionState(status(), session({ state: "mfa_enrolment_required" })), "mfa_enrolment");
    assert.equal(sessionState(status(), session()), "signed_in");
    assert.equal(sessionState(status(), session({ kind: "local" })), "developer");
  });
  it("does not mistake an unreachable API for being signed out", () => {
    assert.equal(sessionState(failed(0), failed(401)), "unavailable");
    assert.equal(sessionState(status(), failed(0)), "unavailable");
    assert.equal(sessionState(status(), failed(503, "unavailable")), "unavailable");
  });
  it("grants only listed permissions to an active session", () => {
    assert.equal(can(session(), "read"), true);
    assert.equal(can(session(), "changes.approve"), false);
    assert.equal(can(session({ state: "mfa_required" }), "read"), false);
    assert.equal(can(undefined, "read"), false);
  });
});

describe("return paths", () => {
  it("keeps paths inside the application", () => {
    assert.equal(safeReturnPath("/recommendations?q=a#top"), "/recommendations?q=a#top");
  });
  it("rejects everything else", () => {
    for (const bad of [
      "https://evil.example/", "//evil.example", "/\\evil.example", "/..//evil.example", "/a/..//evil.example",
      "javascript:alert(1)", "evil", "", null, "/\t/evil.example", "/sign-in", "/sign-in?return=/x",
    ]) {
      assert.equal(safeReturnPath(bad), "/", String(bad));
    }
  });
});

describe("routing", () => {
  it("sends each state to its screen and remembers the page", () => {
    assert.equal(redirectFor("signed_out", "/audit?x=1"), "/sign-in?return=%2Faudit%3Fx%3D1");
    assert.equal(redirectFor("signed_out", "/"), "/sign-in");
    assert.equal(redirectFor("mfa_challenge", "/sign-in?return=%2Faudit"), "/mfa/challenge?return=%2Faudit");
    assert.equal(redirectFor("setup_required", "/audit"), "/setup");
    assert.equal(redirectFor("signed_in", "/sign-in?return=%2Faudit"), "/audit");
    assert.equal(redirectFor("signed_in", "/sign-in?return=https%3A%2F%2Fevil.example"), "/");
    assert.equal(redirectFor("signed_in", "/audit"), null);
    assert.equal(redirectFor("unavailable", "/audit"), null);
  });
  it("never loops", () => {
    for (const state of ["setup_required", "signed_out", "mfa_challenge", "mfa_enrolment", "signed_in", "developer"] as const) {
      let path = "/audit";
      for (let hop = 0; hop < 3; hop++) path = redirectFor(state, path) ?? path;
      assert.equal(redirectFor(state, path), null, state);
    }
  });
});

describe("API client sessions", () => {
  const schema = z.object({ value: z.number() });
  const answer = (code: number, body: unknown) =>
    mock.method(globalThis, "fetch", (async () => new Response(JSON.stringify(body), { status: code })) as typeof fetch);

  it("sends the CSRF token and a JSON body on changes", async () => {
    (globalThis as { document?: unknown }).document = { cookie: "theme=dark; consize_csrf=abc123" };
    const fetch = answer(200, { value: 1 });
    await apiSend("PUT", "/api/thing", schema, { name: "x" });
    const init = fetch.mock.calls[0].arguments[1] as RequestInit;
    assert.equal(init.method, "PUT");
    assert.deepEqual(init.headers, { "X-Consize-CSRF": "abc123", "Content-Type": "application/json" });
    assert.equal(init.body, '{"name":"x"}');
  });
  it("accepts an empty 204", async () => {
    mock.method(globalThis, "fetch", (async () => new Response(null, { status: 204 })) as typeof fetch);
    await apiCommand("POST", "/api/auth/sign-out");
  });
  it("reports the error code and that the session ended", async () => {
    let ended = 0;
    const stop = onSessionEnded(() => ended++);
    answer(401, { error: "sign in to continue", code: "session_expired" });
    await assert.rejects(apiGet("/x", schema), { status: 401, code: "session_expired", message: "sign in to continue" });
    assert.equal(ended, 1);
    mock.restoreAll();
    answer(401, { error: "wrong password", code: "invalid_credentials" });
    await assert.rejects(apiCommand("POST", "/api/auth/sign-in", {}), { code: "invalid_credentials" });
    mock.restoreAll();
    answer(403, { error: "not allowed", code: "permission_denied" });
    await assert.rejects(apiGet("/x", schema), { code: "permission_denied" });
    assert.equal(ended, 1, "only an ended session signs the person out");
    stop();
  });
});
