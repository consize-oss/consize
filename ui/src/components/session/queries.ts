"use client";

import { useQuery } from "@tanstack/react-query";
import { apiGet, ApiError } from "@/lib/api-client";
import { sessionSchema, sessionState, signInStatusSchema, type Session, type SessionState } from "@/lib/session";

// Every query about the session starts with this key. All other keys hold
// product data.
export const SESSION_KEY = "auth";

const retry = (count: number, error: Error) =>
  count < 1 && !(error instanceof ApiError && error.status >= 400 && error.status < 500);

// The answer can change at any moment, so a tab that regains focus asks again.
const fresh = { retry, staleTime: 0, refetchOnWindowFocus: "always" } as const;

export function useSession(): {
  state: SessionState | "loading";
  session: Session | undefined;
  retry: () => void;
} {
  const status = useQuery({
    queryKey: [SESSION_KEY, "status"],
    queryFn: ({ signal }) => apiGet("/api/auth/status", signInStatusSchema, signal),
    ...fresh,
  });
  const current = useQuery({
    queryKey: [SESSION_KEY, "session"],
    queryFn: ({ signal }) => apiGet("/api/auth/session", sessionSchema, signal),
    ...fresh,
  });
  const again = () => {
    void status.refetch();
    void current.refetch();
  };

  // A refusal replaces what was known. Any other failure keeps the last answer,
  // so a short outage does not clear the screen.
  const refused = current.error instanceof ApiError && (current.error.status === 401 || current.error.status === 403);
  const statusAnswer = status.data ?? (status.error as ApiError | null);
  const sessionAnswer = refused ? (current.error as ApiError) : current.data ?? (current.error as ApiError | null);
  if (!statusAnswer || !sessionAnswer) return { state: "loading", session: undefined, retry: again };
  return {
    state: sessionState(statusAnswer, sessionAnswer),
    session: sessionAnswer instanceof ApiError ? undefined : sessionAnswer,
    retry: again,
  };
}
