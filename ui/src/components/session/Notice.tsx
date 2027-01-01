// A plain full-page message, used where there is no application shell.
export function Notice({ title, children }: { title: string; children?: React.ReactNode }) {
  return (
    <main className="min-h-screen flex flex-col items-center justify-center text-center gap-3 px-6">
      <h1 className="text-xl font-semibold text-fg">{title}</h1>
      {children}
    </main>
  );
}
