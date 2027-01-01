import { z } from "zod";
import { problemSchema } from "@/schemas";

export class ApiError extends Error {
  constructor(
    public status: number,
    public problem?: z.infer<typeof problemSchema>,
  ) {
    super(problem?.title ?? (status === 0 ? "Network unreachable" : `Request failed (${status})`));
  }

  // The contract's stable reason. Branch on this, never on the message.
  get code(): string | undefined {
    return this.problem?.code;
  }
}

// The authentication operations answer with { error, code }.
const accessErrorSchema = z.object({ error: z.string(), code: z.string() });

const SESSION_ENDED = new Set(["not_signed_in", "session_expired"]);
const sessionEndedListeners = new Set<() => void>();

// Called whenever a request shows the session is over. Listeners must expect
// one call per failed request and act once.
export function onSessionEnded(listener: () => void): () => void {
  sessionEndedListeners.add(listener);
  return () => sessionEndedListeners.delete(listener);
}

// The API sets this cookie for the page to copy into a header on changes.
function csrfHeaders(): Record<string, string> {
  if (typeof document === "undefined") return {};
  const csrf = /(?:^|;\s*)consize_csrf=([^;]*)/.exec(document.cookie)?.[1];
  return csrf ? { "X-Consize-CSRF": csrf } : {};
}

// Ensure development mocks are ready before retrying API requests.
// Reuse a running worker instead of restarting it for each retry.
export async function prepareApiRetry(): Promise<void> {
  if (
    typeof window !== "undefined"
    && process.env.NODE_ENV === "development"
    && process.env.NEXT_PUBLIC_USE_MOCKS === "true"
  ) {
    const { startMockServiceWorker } = await import("../mocks/browser");
    await startMockServiceWorker();
  }
}

// A lost development mock connection can outlive its successful startup promise.
// Only a manual Retry uses this fallback; real HTTP errors stay on the error card.
export function reloadForMockConnectionFailure(error: unknown): boolean {
  if (
    typeof window !== "undefined"
    && process.env.NODE_ENV === "development"
    && process.env.NEXT_PUBLIC_USE_MOCKS === "true"
    && error instanceof ApiError
    && error.status === 0
  ) {
    window.location.reload();
    return true;
  }
  return false;
}

async function readApiResponse<T>(res: Response, schema: z.ZodType<T>): Promise<T> {
  if (!res.ok) {
    const body = await res.json().catch(() => undefined);
    const problem = problemSchema.safeParse(body);
    const access = accessErrorSchema.safeParse(body);
    const error = new ApiError(
      res.status,
      problem.success ? problem.data
        : access.success ? { title: access.data.error, status: res.status, code: access.data.code }
          : undefined,
    );
    if (res.status === 401 && SESSION_ENDED.has(error.code ?? "")) {
      sessionEndedListeners.forEach((listener) => listener());
    }
    throw error;
  }

  let json: unknown;
  try {
    json = await res.json();
  } catch {
    throw new ApiError(-1, { title: "Response was not valid JSON", status: -1 });
  }
  const parsed = schema.safeParse(json);
  if (!parsed.success) {
    // A 200 with the wrong shape is a contract break, not "unavailable" —
    // keep it distinguishable so schema drift never silently renders.
    throw new ApiError(-1, {
      title: "Response did not match the expected schema",
      status: -1,
      detail: parsed.error.message,
    });
  }
  return parsed.data;
}
export async function apiGet<T>(path: string, schema: z.ZodType<T>, signal?: AbortSignal): Promise<T> {
  let res: Response;
  try {
    await prepareApiRetry();
    res = await fetch(path, { signal, cache: "no-store" });
  } catch {
    throw new ApiError(0);
  }
  return readApiResponse(res, schema);
}

type Method = "POST" | "PUT" | "PATCH" | "DELETE";

async function send(method: Method, path: string, body: unknown, signal?: AbortSignal): Promise<Response> {
  const headers = { ...csrfHeaders(), ...(body === undefined ? {} : { "Content-Type": "application/json" }) };
  try {
    await prepareApiRetry();
    return await fetch(path, {
      method,
      signal,
      cache: "no-store",
      ...(Object.keys(headers).length ? { headers } : {}),
      ...(body === undefined ? {} : { body: JSON.stringify(body) }),
    });
  } catch {
    throw new ApiError(0);
  }
}

// Commands such as discovery use POST without a request body.
export async function apiPost<T>(path: string, schema: z.ZodType<T>, signal?: AbortSignal): Promise<T> {
  return readApiResponse(await send("POST", path, undefined, signal), schema);
}

// A change with a JSON body.
export async function apiSend<T>(
  method: Method, path: string, schema: z.ZodType<T>, body?: unknown, signal?: AbortSignal,
): Promise<T> {
  return readApiResponse(await send(method, path, body, signal), schema);
}

// A change answered with 204 and no body, such as signing out.
export async function apiCommand(method: Method, path: string, body?: unknown, signal?: AbortSignal): Promise<void> {
  const res = await send(method, path, body, signal);
  if (!res.ok) await readApiResponse(res, z.never());
}
