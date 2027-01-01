import { after, before, beforeEach, describe, it } from "node:test";
import assert from "node:assert/strict";
import { createServer, type IncomingMessage, type Server, type ServerResponse } from "node:http";
import type { AddressInfo } from "node:net";
import { forwardToApi } from "./api-proxy";

type Seen = { method?: string; url?: string; headers: IncomingMessage["headers"]; body: string };

describe("API proxy", () => {
  let api: Server;
  let seen: Seen | undefined;
  let answer: (response: ServerResponse) => void;
  const env = { ...process.env };

  before(async () => {
    api = createServer(async (request, response) => {
      let body = "";
      for await (const chunk of request) body += chunk;
      seen = { method: request.method, url: request.url, headers: request.headers, body };
      answer(response);
    });
    await new Promise<void>((resolve) => api.listen(0, "127.0.0.1", resolve));
  });
  after(() => {
    process.env = env;
    api.closeAllConnections();
    return new Promise((resolve) => api.close(resolve));
  });
  beforeEach(() => {
    seen = undefined;
    answer = (response) => response.end("{}");
    process.env.CONSIZE_API_URL = `http://127.0.0.1:${(api.address() as AddressInfo).port}`;
    delete process.env.CONSIZE_TRUST_PROXY;
  });

  const call = (path: string, init: RequestInit = {}, headers: Record<string, string> = {}) => {
    const all = new Headers({ host: "127.0.0.1:3030", ...headers });
    return forwardToApi(new Request(`http://127.0.0.1:3030${path}`, { ...init, headers: all }));
  };

  it("passes on what the API needs to check a request", async () => {
    await call("/api/recommendations/1/execute?a=1&a=2", { method: "POST", body: '{"mode":"approved"}' }, {
      cookie: "consize_session=s; consize_csrf=c",
      origin: "http://127.0.0.1:3030",
      "x-consize-csrf": "c",
      authorization: "Bearer t",
      "content-type": "application/json",
      "idempotency-key": "k",
    });
    assert.equal(seen?.method, "POST");
    assert.equal(seen?.url, "/api/recommendations/1/execute?a=1&a=2");
    assert.equal(seen?.body, '{"mode":"approved"}');
    assert.equal(seen?.headers.cookie, "consize_session=s; consize_csrf=c");
    assert.equal(seen?.headers.origin, "http://127.0.0.1:3030");
    assert.equal(seen?.headers["x-consize-csrf"], "c");
    assert.equal(seen?.headers.authorization, "Bearer t");
    assert.equal(seen?.headers["idempotency-key"], "k");
  });

  it("describes its own connection and drops forwarded headers it cannot trust", async () => {
    await call("/api/health", {}, {
      "x-forwarded-proto": "https", "x-forwarded-host": "evil.example", "x-forwarded-for": "127.0.0.1", forwarded: "for=127.0.0.1",
    });
    assert.equal(seen?.headers["x-forwarded-proto"], "http");
    assert.equal(seen?.headers["x-forwarded-host"], "127.0.0.1:3030");
    assert.equal(seen?.headers["x-forwarded-for"], undefined);
    assert.equal(seen?.headers.forwarded, undefined);
  });

  it("passes forwarded headers on from a proxy it was told to trust", async () => {
    process.env.CONSIZE_TRUST_PROXY = "true";
    await call("/api/health", {}, { "x-forwarded-proto": "https", "x-forwarded-host": "consize.example.com", "x-forwarded-for": "203.0.113.9" });
    assert.equal(seen?.headers["x-forwarded-proto"], "https");
    assert.equal(seen?.headers["x-forwarded-host"], "consize.example.com");
    assert.equal(seen?.headers["x-forwarded-for"], "203.0.113.9");
  });

  it("returns status, cookies and body unchanged", async () => {
    answer = (response) => {
      response.writeHead(403, { "Set-Cookie": ["a=1; HttpOnly; Path=/", "b=2; Path=/"], "Content-Type": "application/json", "X-Request-ID": "req-1" });
      response.end('{"error":"no","code":"permission_denied"}');
    };
    const response = await call("/api/audit/export");
    assert.equal(response.status, 403);
    assert.deepEqual(response.headers.getSetCookie(), ["a=1; HttpOnly; Path=/", "b=2; Path=/"]);
    assert.equal(response.headers.get("x-request-id"), "req-1");
    assert.deepEqual(await response.json(), { error: "no", code: "permission_denied" });
  });

  it("returns an empty answer and a redirect without following it", async () => {
    answer = (response) => { response.writeHead(204); response.end(); };
    assert.equal((await call("/api/auth/sign-out", { method: "POST" })).status, 204);
    answer = (response) => { response.writeHead(303, { Location: "https://idp.example/authorize" }); response.end(); };
    const redirect = await call("/api/auth/sso/callback");
    assert.equal(redirect.status, 303);
    assert.equal(redirect.headers.get("location"), "https://idp.example/authorize");
  });

  it("never lets the path choose another host", async () => {
    for (const path of ["//evil.example/api", "/api/..//evil.example", "/api/%2F%2Fevil.example", "/api/@evil.example"]) {
      seen = undefined;
      assert.equal((await call(path)).status, 200);
      assert.ok(seen, `${path} left the configured API`);
    }
  });

  it("says when the API cannot be reached", async () => {
    process.env.CONSIZE_API_URL = "http://127.0.0.1:1";
    const response = await call("/api/health");
    assert.equal(response.status, 503);
    assert.equal((await response.json()).code, "unavailable");
    process.env.CONSIZE_API_URL = "not an address";
    assert.equal((await call("/api/health")).status, 503);
  });
});
