"use client";

import { useEffect } from "react";
import { usePathname, useRouter } from "next/navigation";
import { redirectFor } from "@/lib/session";
import { useSession } from "./queries";
import { Notice } from "./Notice";

// Shows its content only when this screen suits the session, and otherwise
// sends the person to the one that does.
export function SessionGate({ children }: { children: React.ReactNode }) {
  const { state, retry } = useSession();
  const pathname = usePathname();
  const router = useRouter();
  const allowed = state !== "loading" && state !== "unavailable" && redirectFor(state, pathname) === null;

  useEffect(() => {
    if (state === "loading") return;
    const target = redirectFor(state, window.location.pathname + window.location.search);
    if (target) router.replace(target);
  }, [state, pathname, router]);

  if (state === "unavailable") {
    return (
      <Notice title="Consize can't be reached">
        <p className="text-sm text-fg-secondary max-w-sm">Check that the Consize API is running, then try again.</p>
        <button
          type="button"
          onClick={retry}
          className="h-9 px-4 bg-app-surface border border-app-border rounded-lg text-sm text-fg"
        >
          Try again
        </button>
      </Notice>
    );
  }
  if (!allowed) return <div role="status" aria-label="Loading" className="min-h-screen" />;
  return <>{children}</>;
}
