import { Suspense } from "react";
import { SessionGate } from "@/components/session/SessionGate";
import { Sidebar } from "@/components/shell/Sidebar";
import { Topbar } from "@/components/shell/Topbar";

// The product shell. Nothing here renders, or requests data, until the session
// is known to allow it.
export default function AppLayout({ children }: { children: React.ReactNode }) {
  return (
    <SessionGate>
      {/* Sidebar and Topbar read the URL (scope), which Next requires to
          sit inside Suspense. The fallbacks keep the same footprint so the
          layout doesn't jump. */}
      <Suspense
        fallback={
          <aside className="fixed left-0 top-0 h-dvh w-[var(--sidebar-width)] bg-app-sidebar border-r border-app-border z-50" />
        }
      >
        <Sidebar />
      </Suspense>
      <Suspense
        fallback={
          <header className="fixed top-0 left-[var(--sidebar-width)] right-0 h-14 bg-app-sidebar border-b border-app-border z-40" />
        }
      >
        <Topbar />
      </Suspense>
      <div className="pl-[var(--sidebar-width)] pt-14 min-h-screen">{children}</div>
    </SessionGate>
  );
}
