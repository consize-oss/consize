"use client";

import { useQueryClient } from "@tanstack/react-query";
import { setScenario, type Scenario } from "@/mocks/handlers";
import { SESSION_SCENARIOS, sessionScenario, setSessionScenario, type SessionScenario } from "@/mocks/session";

const SCENARIOS: Scenario[] = [
  "healthy",
  "empty-cluster",
  "no-recommendations",
  "stale",
  "partial-failure",
  "backend-down",
];

// Imported only for explicitly enabled development mocks.

export function ScenarioSwitcher() {
  const queryClient = useQueryClient();

  function apply(next: Scenario) {
    setScenario(next);
    void queryClient.invalidateQueries();
  }

  function applySession(next: SessionScenario) {
    setSessionScenario(next);
    // A fresh load, as after signing in or out.
    window.location.reload();
  }

  return (
    <div className="flex items-center gap-3">
    <label className="flex items-center gap-2 text-xs text-fg-secondary">
      Session
      <select
        aria-label="Mock session"
        className="h-8 px-2 bg-app-surface border border-app-border rounded-lg text-xs font-mono text-slate-300"
        defaultValue={sessionScenario()}
        suppressHydrationWarning
        onChange={(e) => applySession(e.target.value as SessionScenario)}
      >
        {SESSION_SCENARIOS.map((s) => (
          <option key={s} value={s}>
            {s}
          </option>
        ))}
      </select>
    </label>
    <label className="flex items-center gap-2 text-xs text-fg-secondary">
      Demo data
    <select
      aria-label="Mock scenario"
      className="h-8 px-2 bg-app-surface border border-app-border rounded-lg text-xs font-mono text-slate-300"
      defaultValue="healthy"
      onChange={(e) => apply(e.target.value as Scenario)}
    >
      {SCENARIOS.map((s) => (
        <option key={s} value={s}>
          {s}
        </option>
      ))}
    </select>
    </label>
    </div>
  );
}