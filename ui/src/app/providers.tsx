"use client";

import { useState } from "react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { ReactQueryDevtools } from "@tanstack/react-query-devtools";
import { SessionSync } from "@/components/session/SessionSync";

export function Providers({ children }: { children: React.ReactNode }) {
  // useState(() => ...) rather than a module-level singleton: this keeps
  // each request/browser session its own QueryClient under React's
  // concurrent rendering, which matters even before SSR data-fetching
  // is added later.
  const [queryClient] = useState(
    () =>
      new QueryClient({
        defaultOptions: {
          queries: {
            retry: 1,
            staleTime: 10_000,
          },
        },
      }),
  );

  return (
    <QueryClientProvider client={queryClient}>
      <SessionSync />
      {children}
      {process.env.NODE_ENV === "development" && <ReactQueryDevtools initialIsOpen={false} />}
    </QueryClientProvider>
  );
}