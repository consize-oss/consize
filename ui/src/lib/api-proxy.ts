// Runs on the UI server only. Both settings are read per request, so one build
// works for every installation:
//   CONSIZE_API_URL      where this server reaches the API
//   CONSIZE_TRUST_PROXY  "true" when a proxy in front of the UI sets X-Forwarded-*
const DEFAULT_API_URL = "http://127.0.0.1:8080";

// These describe one connection and must not be copied to the next (RFC 9110).
const HOP_BY_HOP = [
  "connection", "keep-alive", "proxy-authenticate", "proxy-authorization",
  "te", "trailer", "transfer-encoding", "upgrade",
];

const FORWARDED = ["forwarded", "x-forwarded-for", "x-forwarded-host", "x-forwarded-proto", "x-forwarded-port"];

function requestHeaders(request: Request): Headers {
  const headers = new Headers(request.headers);
  for (const name of (headers.get("connection") ?? "").split(",")) {
    if (/^[\w-]+$/.test(name.trim())) headers.delete(name.trim());
  }
  const host = headers.get("host") ?? "";
  // fetch sets these itself.
  for (const name of [...HOP_BY_HOP, "host", "content-length", "accept-encoding", "expect"]) headers.delete(name);
  if (process.env.CONSIZE_TRUST_PROXY !== "true") {
    // Anyone could have sent these, so describe the connection ourselves.
    for (const name of FORWARDED) headers.delete(name);
    headers.set("x-forwarded-host", host);
    headers.set("x-forwarded-proto", "http");
  }
  return headers;
}

function failure(code: string, error: string): Response {
  return Response.json({ error, code }, { status: 503, headers: { "Cache-Control": "no-store" } });
}

export async function forwardToApi(request: Request): Promise<Response> {
  const { pathname, search } = new URL(request.url);
  let target: URL;
  try {
    // Only the path and query come from the request, never the host.
    target = new URL(process.env.CONSIZE_API_URL || DEFAULT_API_URL);
    target.pathname = target.pathname.replace(/\/$/, "") + pathname;
    target.search = search;
  } catch {
    console.error("CONSIZE_API_URL is not a valid address");
    return failure("unavailable", "the Consize API address is not configured correctly");
  }
  const init: RequestInit & { duplex?: "half" } = {
    method: request.method,
    headers: requestHeaders(request),
    redirect: "manual",
    cache: "no-store",
    signal: request.signal,
  };
  if (request.body) {
    init.body = request.body;
    init.duplex = "half";
  }
  let response: Response;
  try {
    response = await fetch(target, init);
  } catch {
    return failure("unavailable", "the Consize API is not reachable");
  }
  const headers = new Headers(response.headers);
  // fetch has already decoded the body.
  for (const name of [...HOP_BY_HOP, "content-encoding", "content-length"]) headers.delete(name);
  return new Response(response.body, { status: response.status, headers });
}
