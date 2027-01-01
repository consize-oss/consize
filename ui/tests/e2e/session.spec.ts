import { expect, test, type Page } from "../../../tools/ci/node_modules/@playwright/test/index.js";

type Answer = { status: number; body: unknown };

const signInStatus = { authentication_enabled: true, setup_required: false, setup_allowed: true, local_sign_in_enabled: true, sso: { enabled: false } };
const active = { state: "active", kind: "user", user: { id: "usr_1", display_name: "Sam" }, permissions: ["read"] };
const signedOut: Answer = { status: 401, body: { error: "sign in to continue", code: "not_signed_in" } };

// Serves the session endpoints and records product requests, so a test can
// prove that none were made.
async function serve(page: Page, answers: { status?: Answer; session: () => Answer }) {
  const product: string[] = [];
  await page.route("**/api/**", (route) => {
    const path = new URL(route.request().url()).pathname;
    let answer: Answer;
    if (path === "/api/auth/status") answer = answers.status ?? { status: 200, body: signInStatus };
    else if (path === "/api/auth/session") answer = answers.session();
    else {
      product.push(path);
      answer = { status: 404, body: { error: "not found", code: "not_found" } };
    }
    return route.fulfill({ status: answer.status, json: answer.body });
  });
  return product;
}

test("a signed-out visitor goes to sign-in without any product request", async ({ page }) => {
  const product = await serve(page, { session: () => signedOut });
  await page.goto("/audit?q=1");
  await expect(page).toHaveURL(/\/sign-in\?return=%2Faudit%3Fq%3D1$/);
  await expect(page.getByRole("heading", { name: "Sign in" })).toBeVisible();
  await expect(page.getByRole("navigation", { name: "Primary" })).toHaveCount(0);
  expect(product).toEqual([]);
});

test("setup and multi-factor states go to their screens", async ({ page }) => {
  await serve(page, { status: { status: 200, body: { ...signInStatus, setup_required: true } }, session: () => signedOut });
  await page.goto("/policies");
  await expect(page).toHaveURL(/\/setup$/);
  await page.unrouteAll();
  await serve(page, { session: () => ({ status: 200, body: { ...active, state: "mfa_required", permissions: [] } }) });
  await page.goto("/sign-in");
  await expect(page).toHaveURL(/\/mfa\/challenge$/);
});

test("signing in returns to the page, and an external return address is ignored", async ({ page }) => {
  await serve(page, { session: () => ({ status: 200, body: active }) });
  await page.goto("/sign-in?return=%2Faudit");
  await expect(page).toHaveURL(/\/audit$/);
  await page.goto("/sign-in?return=https%3A%2F%2Fevil.example");
  await expect(page).toHaveURL("http://127.0.0.1:3031/");
});

test("an unreachable API is not shown as signed out", async ({ page }) => {
  let down = true;
  await serve(page, {
    session: () => down ? { status: 503, body: { error: "unavailable", code: "unavailable" } } : { status: 200, body: active },
  });
  await page.goto("/audit");
  await expect(page.getByRole("heading", { name: "Consize can't be reached" })).toBeVisible();
  await expect(page).toHaveURL(/\/audit$/);
  down = false;
  await page.getByRole("button", { name: "Try again" }).click();
  await expect(page.getByRole("navigation", { name: "Primary" })).toBeVisible();
});

test("an ended session leaves every tab and stays gone on Back", async ({ context }) => {
  let signedIn = true;
  const answers = { session: () => signedIn ? { status: 200, body: active } : signedOut };
  const first = await context.newPage();
  const second = await context.newPage();
  await serve(first, answers);
  await serve(second, answers);
  // An earlier page, so Back has somewhere in the application to go.
  await first.goto("/policies");
  await first.goto("/audit");
  await second.goto("/reports");
  await expect(second.getByRole("navigation", { name: "Primary" })).toBeVisible();
  await expect(first.getByRole("navigation", { name: "Primary" })).toBeVisible();

  signedIn = false;
  // A focused tab rechecks its session, and tells the others.
  await first.evaluate(() => window.dispatchEvent(new Event("visibilitychange")));
  await expect(first).toHaveURL(/\/sign-in\?return=%2Faudit$/, { timeout: 20_000 });
  await expect(second).toHaveURL(/\/sign-in\?return=%2Freports$/, { timeout: 20_000 });

  await first.goBack();
  await expect(first.getByRole("navigation", { name: "Primary" })).toHaveCount(0);
  const stored = await first.evaluate(() => JSON.stringify([{ ...localStorage }, { ...sessionStorage }]));
  expect(stored).not.toMatch(/usr_1|Sam|session|password/);
});
