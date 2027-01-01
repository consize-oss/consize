import { SessionGate } from "@/components/session/SessionGate";

// Signed-out screens: no shell and no product requests.
export default function AuthLayout({ children }: { children: React.ReactNode }) {
  return <SessionGate>{children}</SessionGate>;
}
