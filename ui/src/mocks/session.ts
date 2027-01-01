import { http, HttpResponse } from "msw";
import type { Permission, Session, SignInStatus } from "@/lib/session";

export const SESSION_SCENARIOS = [
  "developer",
  "admin",
  "operator",
  "viewer",
  "signed-out",
  "setup-required",
  "mfa-challenge",
  "mfa-enrolment",
  "api-unavailable",
] as const;
export type SessionScenario = (typeof SESSION_SCENARIOS)[number];

// Kept for the tab so a reload shows the same scenario. It is a demo setting,
// not anything about a real session.
const STORAGE_KEY = "consize-demo-session";

export function sessionScenario(): SessionScenario {
  const saved = typeof sessionStorage === "undefined" ? null : sessionStorage.getItem(STORAGE_KEY);
  return SESSION_SCENARIOS.find((name) => name === saved) ?? "developer";
}

export function setSessionScenario(next: SessionScenario) {
  sessionStorage.setItem(STORAGE_KEY, next);
}

const OPERATOR: Permission[] = ["read", "discovery.run", "recommendations.review", "changes.request", "changes.recover"];
const ADMIN: Permission[] = [
  "read", "discovery.run", "recommendations.review", "changes.approve", "changes.recover",
  "policies.manage", "integrations.manage", "access.manage",
];

function person(id: string, name: string, permissions: Permission[]): Session {
  return { state: "active", kind: "user", user: { id, display_name: name }, permissions };
}

function sessionFor(name: SessionScenario): Session | null {
  switch (name) {
    case "developer": return { state: "active", kind: "local", permissions: [...new Set([...ADMIN, ...OPERATOR])] };
    case "admin": return person("usr_1", "Sam", ADMIN);
    case "operator": return person("usr_2", "Kim", OPERATOR);
    case "viewer": return person("usr_3", "Ade", ["read"]);
    case "mfa-challenge": return { state: "mfa_required", kind: "user", user: { display_name: "Sam" }, permissions: [] };
    case "mfa-enrolment": return { state: "mfa_enrolment_required", kind: "user", user: { display_name: "Sam" }, permissions: [] };
    default: return null;
  }
}

const down = () => HttpResponse.json({ error: "the service is unavailable", code: "unavailable" }, { status: 503 });

export const sessionHandlers = [
  http.get("*/api/auth/status", () => {
    const name = sessionScenario();
    if (name === "api-unavailable") return down();
    const status: SignInStatus = {
      authentication_enabled: name !== "developer", setup_required: name === "setup-required", setup_allowed: true,
      local_sign_in_enabled: true, sso: { enabled: false }, email_configured: false, passkeys_available: false,
      installation_name: "Consize",
    };
    return HttpResponse.json(status);
  }),
  http.get("*/api/auth/session", () => {
    const name = sessionScenario();
    if (name === "api-unavailable") return down();
    const session = sessionFor(name);
    return session
      ? HttpResponse.json(session)
      : HttpResponse.json({ error: "sign in to continue", code: "not_signed_in" }, { status: 401 });
  }),
];
