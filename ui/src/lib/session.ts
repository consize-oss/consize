// Who is signed in, what they may do, and which screen that calls for. These
// rules only shape what the UI shows. The server decides every request.
import { z } from "zod";
import type { components } from "../../lib/generated/api";
import { ApiError } from "./api-client";

type Schemas = components["schemas"];
export type Session = Schemas["Session"];
export type Permission = Schemas["Permission"];
export type SignInStatus = Schemas["SignInStatus"];

// Unknown permissions are kept as text, so a newer API does not break sign-in.
export const sessionSchema = z.object({
  state: z.enum(["active", "mfa_required", "mfa_enrolment_required"]),
  kind: z.enum(["user", "token", "local"]),
  user: z.looseObject({ display_name: z.string() }).optional(),
  permissions: z.array(z.string()),
  idle_expires_at: z.string().optional(),
  absolute_expires_at: z.string().optional(),
  recent_auth_expires_at: z.string().optional(),
}) as unknown as z.ZodType<Session>;

export const signInStatusSchema = z.looseObject({
  authentication_enabled: z.boolean(),
  setup_required: z.boolean(),
  setup_allowed: z.boolean(),
  local_sign_in_enabled: z.boolean(),
  sso: z.looseObject({ enabled: z.boolean(), display_name: z.string().optional() }),
}) as unknown as z.ZodType<SignInStatus>;

export type SessionState =
  | "setup_required"
  | "signed_out"
  | "mfa_challenge"
  | "mfa_enrolment"
  | "signed_in"
  | "developer"
  | "unavailable";

// Each argument is the answer, or the error that came instead. An API that does
// not answer is "unavailable", which is not the same as being signed out.
export function sessionState(status: SignInStatus | ApiError, session: Session | ApiError): SessionState {
  if (status instanceof ApiError) return "unavailable";
  if (status.setup_required) return "setup_required";
  if (session instanceof ApiError) {
    if (session.code === "mfa_required") return "mfa_challenge";
    if (session.code === "mfa_enrolment_required") return "mfa_enrolment";
    return session.status === 401 ? "signed_out" : "unavailable";
  }
  if (session.state === "mfa_required") return "mfa_challenge";
  if (session.state === "mfa_enrolment_required") return "mfa_enrolment";
  return session.kind === "local" ? "developer" : "signed_in";
}

// Components ask for a permission, never for a role.
export function can(session: Session | undefined, permission: Permission): boolean {
  return session?.state === "active" && session.permissions.includes(permission);
}

const SCREENS = {
  setup_required: "/setup",
  signed_out: "/sign-in",
  mfa_challenge: "/mfa/challenge",
  mfa_enrolment: "/mfa/enrol",
} as const;

const SIGNED_OUT_PATHS: readonly string[] = Object.values(SCREENS);

const ORIGIN = "https://consize.invalid";

// Only a path inside this application may be returned to. Anything else, such
// as another site, a protocol-relative or a script URL, becomes the home page.
export function safeReturnPath(raw: string | null | undefined): string {
  if (!raw || !raw.startsWith("/") || raw.startsWith("//") || /[\\\u0000-\u001f\u007f]/.test(raw)) return "/";
  const url = new URL(raw, ORIGIN);
  // Dot segments can normalise into a protocol-relative path, so check again.
  if (url.origin !== ORIGIN || url.pathname.startsWith("//") || SIGNED_OUT_PATHS.includes(url.pathname)) return "/";
  return url.pathname + url.search + url.hash;
}

// Where to send someone at `path` (pathname with query), or null to stay.
export function redirectFor(state: SessionState, path: string): string | null {
  // Keep the page as it is while the API cannot be reached.
  if (state === "unavailable") return null;
  const url = new URL(path, ORIGIN);
  const onSignedOutPath = SIGNED_OUT_PATHS.includes(url.pathname);
  if (state === "signed_in" || state === "developer") {
    return onSignedOutPath ? safeReturnPath(url.searchParams.get("return")) : null;
  }
  const screen = SCREENS[state];
  if (url.pathname === screen) return null;
  const back = safeReturnPath(onSignedOutPath ? url.searchParams.get("return") : path);
  return state === "setup_required" || back === "/" ? screen : `${screen}?return=${encodeURIComponent(back)}`;
}
