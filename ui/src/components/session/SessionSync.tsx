"use client";

import { useEffect, useRef } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { onSessionEnded } from "@/lib/api-client";
import { SESSION_KEY, useSession } from "./queries";

const CHANNEL = "consize-session";

// Keeps one person's data from outliving their session, here and in other tabs.
export function SessionSync() {
  const queryClient = useQueryClient();
  const { state, session } = useSession();
  // "" is nobody. Undefined is not known yet.
  const person =
    state === "loading" || state === "unavailable" ? undefined
      : state === "signed_in" ? session?.user?.id ?? session?.user?.display_name ?? session?.kind ?? ""
        : "";
  const previous = useRef<string>(undefined);

  useEffect(() => {
    const recheck = () => {
      void queryClient.invalidateQueries({ queryKey: [SESSION_KEY] }, { cancelRefetch: false });
    };
    const stopListening = onSessionEnded(recheck);
    const channel = typeof BroadcastChannel === "undefined" ? null : new BroadcastChannel(CHANNEL);
    channel?.addEventListener("message", recheck);
    // A page restored by Back still holds what it showed, so load it again.
    const restored = (event: PageTransitionEvent) => {
      if (event.persisted) window.location.reload();
    };
    window.addEventListener("pageshow", restored);
    return () => {
      stopListening();
      channel?.close();
      window.removeEventListener("pageshow", restored);
    };
  }, [queryClient]);

  useEffect(() => {
    if (person === undefined) return;
    const before = previous.current;
    previous.current = person;
    if (before === undefined || before === person) return;
    // Tell other tabs to check. The message carries nothing.
    if (typeof BroadcastChannel !== "undefined") {
      const channel = new BroadcastChannel(CHANNEL);
      channel.postMessage("changed");
      channel.close();
    }
    // Someone signed out or changed: a fresh page drops everything in memory.
    if (before !== "") {
      queryClient.clear();
      window.location.reload();
    }
  }, [person, queryClient]);

  return null;
}
