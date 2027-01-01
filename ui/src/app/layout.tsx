import type { Metadata } from "next";
import "@fontsource-variable/inter";
import "@fontsource-variable/geist-mono";
import "./globals.css";
import { Providers } from "./providers";

export const metadata: Metadata = {
  title: "Consize — Control Plane",
  description: "Policy-governed infrastructure optimization dashboard",
};

// Runs before first paint: saved choice, else the system preference
// (PRD §5.1), else dark. Doing this in an effect would flash the wrong theme.
const THEME_INIT_SCRIPT = `
  try {
    var t = localStorage.getItem('consize-theme');
    if (t !== 'light' && t !== 'dark') {
      t = window.matchMedia('(prefers-color-scheme: light)').matches ? 'light' : 'dark';
    }
    document.documentElement.dataset.theme = t;
  } catch (e) {}
`;

export default async function RootLayout({ children }: { children: React.ReactNode }) {
  const ScenarioSwitcher = process.env.NODE_ENV === "development" && process.env.NEXT_PUBLIC_USE_MOCKS === "true"
    ? (await import("@/components/dev/ScenarioSwitcher")).ScenarioSwitcher
    : null;
  return (
    <html data-theme="dark" lang="en" suppressHydrationWarning>
      <head>
        <script dangerouslySetInnerHTML={{ __html: THEME_INIT_SCRIPT }} />
      </head>
      <body className="bg-app-bg text-fg font-sans antialiased selection:bg-ok-bg-strong selection:text-ok-fg">
        <Providers>
          {children}
          {ScenarioSwitcher && (
            <div className="fixed bottom-3 right-3 z-50">
              <ScenarioSwitcher />
            </div>
          )}
        </Providers>
      </body>
    </html>
  );
}
