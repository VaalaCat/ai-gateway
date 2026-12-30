import { expect, test, type Page, type APIRequestContext } from "@playwright/test";
import { mkdir } from "node:fs/promises";
import { execFileSync } from "node:child_process";
import type { BillingAccount, BillingPlan, FundingSource } from "../src/lib/types/budget";

const api = `${process.env.AIGW_BILLING_TEST_ORIGIN ?? "http://localhost:8140"}/api`;
const web = process.env.AIGW_BILLING_TEST_ORIGIN ?? "http://localhost:8141";
const password = "billing-e2e-password-strong";

async function token(request: APIRequestContext, username: string, password: string) {
  const res = await request.post(`${api}/login`, { data: { username, password } });
  expect(res.ok(), await res.text()).toBeTruthy();
  return (await res.json()).token as string;
}
function headers(jwt: string) {
  return { Authorization: `Bearer ${jwt}` };
}
async function switchUser(page: Page, jwt: string, path: string) {
  await page.context().addCookies([{ name: "token", value: jwt, url: web }]);
  if (page.url().startsWith(web)) {
    await page.evaluate((value) => localStorage.setItem("token", value), jwt);
  } else {
    await page.addInitScript((value) => {
      if (!localStorage.getItem("token")) localStorage.setItem("token", value);
    }, jwt);
  }
  await page.goto(`${web}${path}`);
}

test("admin grants, user purchases and retries, and accounts stay isolated", async ({ page, request }) => {
  await page.context().addCookies([{ name: "locale", value: "en", url: web }]);
  page.setDefaultTimeout(8_000);
  const admin = await token(request, "admin", "chart-e2e-password-strong");
  const suffix = Date.now().toString(36);
  const name = `Gateway package ${suffix}`;
  const username = `billing-${suffix}`;
  const createUser = async (user: string) => {
    const res = await request.post(`${api}/admin/users`, {
      headers: headers(admin),
      data: { username: user, password },
    });
    expect(res.status(), await res.text()).toBe(201);
    return (await res.json()).id as number;
  };
  const userId = await createUser(username);
  await createUser(`${username}-second`);
  const wallet = await request.put(`${api}/admin/users/${userId}/quota`, {
    headers: headers(admin),
    data: { delta: 10_000_000 },
  });
  expect(wallet.ok(), await wallet.text()).toBeTruthy();

  await switchUser(page, admin, "/admin/plans/");
  await page.getByRole("button", { name: "New package" }).click();
  const dialog = page.getByRole("dialog");
  await dialog.getByLabel("Name", { exact: true }).fill(name);
  await dialog.getByLabel("Price (USD)").fill("20");
  await dialog.getByRole("button", { name: "Add quota rule" }).click();
  await dialog.getByLabel("Limit", { exact: true }).fill("20");
  await dialog.getByLabel("Period", { exact: true }).click();
  await page.getByRole("option", { name: "Daily", exact: true }).click();
  await dialog.getByRole("button", { name: "Save rule" }).click();
  await dialog.getByRole("button", { name: "Add quota rule" }).click();
  await dialog.getByLabel("Metric", { exact: true }).click();
  await page.getByRole("option", { name: "Tokens", exact: true }).click();
  await dialog.getByLabel("Limit", { exact: true }).fill("1000");
  await dialog.getByLabel("Period", { exact: true }).click();
  await page.getByRole("option", { name: "Fixed duration", exact: true }).click();
  await dialog.getByLabel("Duration (hours)").fill("5");
  await dialog.getByRole("button", { name: "Save rule" }).click();
  await dialog.getByRole("button", { name: "Save", exact: true }).click();
  const planRow = page.getByRole("row").filter({ hasText: name });
  await expect(planRow).toBeVisible();
  await planRow.getByRole("button", { name: "Actions" }).click();
  await page.getByRole("menuitem", { name: "Quota rules" }).click();
  await expect(page.getByText("Calls · Daily at 00:00 (UTC)", { exact: true })).toBeVisible();
  await expect(page.getByText("Tokens · Every 5 hours", { exact: true })).toBeVisible();

  const shots = process.env.AIGW_BILLING_SCREENSHOTS;
  if (shots) {
    await mkdir(shots, { recursive: true });
    await page.screenshot({ path: `${shots}/t11-plans-desktop.png` });
  }
  await page.goto(`${web}/users/`);
  const userRow = page.getByRole("row").filter({ has: page.getByText(username, { exact: true }) });
  await userRow.click();
  await page.getByRole("button", { name: "Grant package", exact: true }).click();
  await page.getByLabel("Package template", { exact: true }).click();
  await page.getByRole("option", { name, exact: true }).click();
  await page.getByRole("button", { name: "Grant package", exact: true }).last().click();
  await expect(page.getByText(name, { exact: true })).toBeVisible();

  const user = await token(request, username, password);
  const readAccount = async (jwt: string) => {
    const res = await request.get(`${api}/billing/account`, { headers: headers(jwt) });
    expect(res.ok(), await res.text()).toBeTruthy();
    return (await res.json()) as BillingAccount;
  };
  const initial = await readAccount(user);
  expect(initial.subscriptions).toHaveLength(1);
  expect(initial.history[0].grant_method).toBe("grant");
  expect(initial.quota).toBe(10_000_000);

  await switchUser(page, user, "/billing/");
  await expect(page.getByRole("tab", { name: "Consumption records" })).toHaveAttribute("aria-selected", "true");
  await page.getByRole("tab", { name: "Buy packages" }).click();
  const card = page
    .getByRole("region", { name: "Buy packages" })
    .locator('[data-slot="card"]')
    .filter({ hasText: name });
  await expect(card.getByText("Every 5 hours", { exact: true })).toBeVisible();
  await card.getByRole("button", { name: "Buy plan" }).click();
  const requestBodies: { operation_id: string; expected_price: number }[] = [];
  await page.route("**/api/billing/plans/*/purchase", async (route) => {
    requestBodies.push(route.request().postDataJSON());
    if (requestBodies.length === 1) {
      const response = await route.fetch();
      expect(response.status()).toBe(201);
      await route.abort();
    } else await route.continue();
  });
  if (shots) await page.screenshot({ path: `${shots}/t11-purchase-desktop.png`, animations: "disabled" });
  await page.getByRole("button", { name: "Confirm purchase" }).click();
  await expect(page.getByText(/Could not confirm the purchase/)).toBeVisible();
  await page.getByRole("button", { name: "Confirm purchase" }).click();
  await expect(page.getByText("Package purchased.")).toBeVisible();
  expect(requestBodies).toHaveLength(2);
  expect(requestBodies[0]).toEqual(requestBodies[1]);

  await page.getByRole("tab", { name: "Consumption records" }).click();
  await page.getByRole("button", { name: "Package history", exact: true }).click();
  await expect(page.getByRole("region", { name: "Package history" }).getByText(name, { exact: true })).toHaveCount(2);
  await page.getByRole("button", { name: "Back to consumption records" }).click();
  await page.getByRole("tab", { name: "Account overview" }).click();
  const active = page.getByRole("region", { name: "Active packages" });
  await expect(active.getByRole("heading", { name, exact: true })).toHaveCount(2);
  await expect(page.getByText("$ 80.00", { exact: true })).toBeVisible();
  await expect(active.getByRole("progressbar", { name: "Calls" })).toHaveCount(2);
  await expect(page.getByRole("region", { name: "Package history" }).getByText(name, { exact: true })).toHaveCount(2);
  if (shots) await page.screenshot({ path: `${shots}/t11-account-desktop.png` });
  await page.setViewportSize({ width: 390, height: 844 });
  await expect.poll(() => page.evaluate(() => document.documentElement.scrollWidth)).toBe(390);
  const tabs = page.getByRole("tablist", { name: "Billing" });
  await expect
    .poll(async () => {
      const list = await tabs.boundingBox();
      const shop = await tabs.getByRole("tab", { name: "Buy packages" }).boundingBox();
      return !!list && !!shop && shop.y + shop.height <= list.y + list.height;
    })
    .toBeTruthy();
  if (shots) await page.screenshot({ path: `${shots}/t11-account-mobile.png`, fullPage: true });

  const listing = await request.get(`${api}/admin/billing/plans`, { headers: headers(admin) });
  const plan = ((await listing.json()).data as BillingPlan[]).find((p) => p.name === name)!;
  const edit = await request.put(`${api}/admin/billing/plans/${plan.id}`, {
    headers: headers(admin),
    data: {
      ...plan,
      name: "Changed template",
      price: 3_000_000,
      quotas: [{ metric: "calls", limit: 5, period: { kind: "monthly" } }],
    },
  });
  expect(edit.ok(), await edit.text()).toBeTruthy();
  const after = await readAccount(user);
  expect(after.quota).toBe(8_000_000);
  expect(after.history.filter((p: FundingSource) => p.grant_method === "purchase")).toHaveLength(1);
  expect(after.subscriptions.map((sub) => [sub.name, sub.quotas.length])).toEqual([
    [name, 2],
    [name, 2],
  ]);

  const second = await token(request, `${username}-second`, password);
  // 在同一个 Next 页面和 QueryClient 中模拟切换身份。
  await page.evaluate((jwt) => {
    const oldValue = localStorage.getItem("token");
    localStorage.setItem("token", jwt);
    window.dispatchEvent(new StorageEvent("storage", { key: "token", oldValue, newValue: jwt }));
  }, second);
  await expect(page.getByText("No active packages.")).toBeVisible();
  await expect(page.getByText(name, { exact: true })).toHaveCount(0);
  const adminRequests: string[] = [];
  page.on("request", (req) => {
    if (req.url().includes("/api/admin/billing/")) adminRequests.push(req.url());
  });
  await switchUser(page, second, "/admin/plans/");
  await expect(page.getByText("Administrator access required.")).toBeVisible();
  expect(adminRequests).toEqual([]);
  const forbidden = await request.get(`${api}/admin/billing/funding-sources?user_id=${userId}`, {
    headers: headers(second),
  });
  expect(forbidden.status()).toBe(403);

  await page.setViewportSize({ width: 1280, height: 720 });
  await switchUser(page, admin, "/users/");
  await userRow.click();
  const granted = page.getByRole("article", { name, exact: true }).filter({ hasText: "Granted" });
  await granted.getByRole("button", { name: "Edit priority" }).click();
  await granted.getByRole("spinbutton", { name: "Priority" }).fill("17");
  await granted.getByRole("button", { name: "Save", exact: true }).click();
  await expect(granted.getByText("Priority: 17", { exact: true })).toBeVisible();
  await granted.getByRole("button", { name: "Stop package", exact: true }).click();
  await granted.getByRole("button", { name: "Stop package", exact: true }).last().click();
  await expect(granted.getByText("Expired", { exact: true })).toBeVisible();
  const stopped = await readAccount(user);
  expect(stopped.subscriptions).toHaveLength(1);
  expect(stopped.history).toHaveLength(2);
});

test("package tables paginate correctly and billing navigation stays in place", async ({ page, request }) => {
  page.setDefaultTimeout(8_000);
  await page.context().addCookies([{ name: "locale", value: "en", url: web }]);
  const admin = await token(request, "admin", "chart-e2e-password-strong");
  const auth = { headers: headers(admin) };
  const suffix = Date.now().toString(36);
  const user = `lists-${suffix}`;
  const userResponse = await request.post(`${api}/admin/users`, { ...auth, data: { username: user, password } });
  expect(userResponse.ok(), await userResponse.text()).toBeTruthy();
  const userId = (await userResponse.json()).id;
  const plans: BillingPlan[] = [];
  for (let i = 0; i < 12; i++) {
    const response = await request.post(`${api}/admin/billing/plans`, { ...auth, data: {
      name: `List ${suffix} ${String(i).padStart(2, "0")}`,
      description: `List description ${suffix} mark-${i}`,
      price: (12 - i) * 100_000,
      duration_days: 30, priority: i, purchasable: i % 2 === 0,
      quotas: [{ metric: "calls", limit: 100 + i, period: { kind: "lifetime" } }],
    } });
    expect(response.ok(), await response.text()).toBeTruthy();
    plans.push(await response.json());
  }
  for (const plan of plans) {
    const response = await request.post(`${api}/admin/users/${userId}/funding-sources`, {
      ...auth, data: { plan_id: plan.id, operation_id: `lists-${suffix}-${plan.id}` },
    });
    expect(response.ok(), await response.text()).toBeTruthy();
  }

  const shots = process.env.AIGW_BILLING_SCREENSHOTS;
  if (shots) await mkdir(shots, { recursive: true });
  const shot = async (name: string) => {
    if (shots) await page.screenshot({ path: `${shots}/${name}.png`, animations: "disabled" });
  };
  await switchUser(page, admin, "/admin/plans/");
  const search = page.getByPlaceholder("Search name or description");
  await search.fill(`List description ${suffix}`);
  await expect(page.getByText("12 records", { exact: true })).toBeVisible();
  const table = page.getByRole("table");
  await table.getByRole("button", { name: "Price (USD)" }).click();
  await expect(table.getByRole("row").nth(1)).toContainText(plans[11].name);
  await page.getByRole("button", { name: "Next page" }).click();
  await expect(table.getByRole("row").nth(1)).toContainText(plans[1].name);
  await page.getByRole("combobox").filter({ hasText: "10 per page" }).click();
  await page.getByRole("option", { name: "20 per page" }).click();
  await expect(table.getByRole("row")).toHaveCount(13);
  await page.getByRole("button", { name: "Columns" }).click();
  await page.getByRole("checkbox", { name: "Priority" }).click();
  await expect(table.getByRole("columnheader", { name: "Priority" })).toHaveCount(0);
  await page.keyboard.press("Escape");
  const availability = page.getByRole("combobox", { name: "Allow purchase" });
  await availability.click();
  await page.getByRole("option", { name: "Available to buy" }).click();
  await expect(page.getByText("6 records", { exact: true })).toBeVisible();
  const target = plans[0];
  const planURL = `${api}/admin/billing/plans/${target.id}`;
  const oldRow = table.getByRole("row").filter({ hasText: target.name });
  await expect(oldRow).toContainText("$ 12.00");
  const changed = await request.put(planURL, { ...auth, data: {
    ...target, description: `${target.description} updated`, price: 2_700_000,
    quotas: [{ ...target.quotas[0], limit: 777 }],
  } });
  expect(changed.ok(), await changed.text()).toBeTruthy();
  await expect(oldRow).toContainText("$ 12.00");
  await page.getByRole("switch", { name: `Allow purchase: ${plans[0].name}` }).click();
  await expect(page.getByText("5 records", { exact: true })).toBeVisible();
  const updated = await request.get(planURL, auth);
  expect(updated.ok(), await updated.text()).toBeTruthy();
  expect(await updated.json()).toMatchObject({ purchasable: false, price: 2_700_000, description: `${target.description} updated`, quotas: [{ limit: 777 }] });
  await availability.click();
  await page.getByRole("option", { name: "Grant only" }).click();
  await expect(page.getByText("7 records", { exact: true })).toBeVisible();
  await shot("plans-desktop");
  await page.getByRole("switch", { name: `Allow purchase: ${plans[0].name}` }).click();
  await expect(page.getByText("6 records", { exact: true })).toBeVisible();

  const jwt = await token(request, user, password);
  const billingTitle = page.getByRole("heading", { name: "Billing", exact: true, level: 1 });
  const tabs = page.getByRole("tablist", { name: "Billing" });
  const history = page.getByRole("region", { name: "Package history" });
  const coordinates = async () => {
    await expect(billingTitle).toHaveCount(1);
    const title = (await billingTitle.boundingBox())!;
    const tab = (await tabs.boundingBox())!;
    expect(tab.y).toBeGreaterThanOrEqual(title.y + title.height);
    return [title.x, title.y, tab.x, tab.y, tab.height];
  };
  for (const [width, mode] of [[1280, "desktop"], [390, "mobile"]] as const) {
    await page.setViewportSize({ width, height: 844 });
    await switchUser(page, jwt, "/billing/");
    const historyButton = page.getByRole("button", { name: "Package history", exact: true });
    await expect(historyButton).toBeVisible();
    const base = await coordinates();
    await shot(`billing-consumption-${mode}`);
    await historyButton.click();
    await expect(history.getByText("12 records", { exact: true })).toBeVisible();
    expect(await coordinates()).toEqual(base);
    await expect(history.getByRole("columnheader")).toHaveCount(6);
    await expect(history.getByRole("columnheader", { name: "Paid", exact: true })).toBeVisible();
    if (mode === "desktop") {
      const pageTwo = page.waitForResponse((r) => r.ok() && /\/billing\/account\?page=2&page_size=10$/.test(r.url()));
      await history.getByRole("button", { name: "Next page" }).click();
      await pageTwo;
      await expect(history.getByRole("row")).toHaveCount(3);
      const sizeChange = page.waitForResponse((r) => r.ok() && /\/billing\/account\?page=1&page_size=20$/.test(r.url()));
      await history.getByRole("combobox").click();
      await page.getByRole("option", { name: "20 per page" }).click();
      await sizeChange;
      await expect(history.getByRole("row")).toHaveCount(13);
    }
    await shot(`billing-history-${mode}`);
    await page.getByRole("button", { name: "Back to consumption records" }).click();
    await expect(historyButton).toBeVisible();
    for (const [name, content, filename] of [
      ["Account overview", "Active packages", "account"],
      ["Buy packages", "Buy packages", "shop"],
    ]) {
      await tabs.getByRole("tab", { name }).click();
      await expect(page.getByRole("region", { name: content, exact: true })).toBeVisible();
      expect(await coordinates()).toEqual(base);
      await expect.poll(() => page.evaluate(() => document.documentElement.scrollWidth)).toBe(width);
      await shot(`billing-${filename}-${mode}`);
    }
  }
  const accountResponse = await request.get(`${api}/billing/account?page_size=20`, { headers: headers(jwt) });
  const account = await accountResponse.json() as BillingAccount;
  expect(account.subscriptions.find((s) => s.name === plans[0].name)?.quotas[0]?.limit).toBe(100);
  expect(account.history).toHaveLength(12);
});

test("request logs filter the charged instance and keep user boundaries", async ({ page, request }) => {
  const fixtureLogDB = process.env.AIGW_BILLING_FIXTURE_LOG_DB;
  test.skip(!fixtureLogDB, "Requires a writable, isolated billing fixture log database");
  expect(new URL(web).hostname).toBe("127.0.0.1");
  expect(fixtureLogDB).toMatch(/^\/tmp\/ai-gateway-chart-e2e-funding\.[^/]+\/log\.db$/);
  await page.context().addCookies([{ name: "locale", value: "en", url: web }]);
  const admin = await token(request, "admin", "chart-e2e-password-strong");
  const auth = { headers: headers(admin) };
  const suffix = Date.now().toString(36);
  const packageName = `Pro ${suffix}`;
  async function post(path: string, data: object) {
    const res = await request.post(`${api}${path}`, { ...auth, data });
    expect(res.ok(), await res.text()).toBeTruthy();
    return res.json();
  }
  const a = await post("/admin/users", { username: `log-a-${suffix}`, password });
  const b = await post("/admin/users", { username: `log-b-${suffix}`, password });
  const template = await post("/admin/billing/plans", {
    name: packageName, description: "", price: 100, duration_days: 1, priority: 1, purchasable: true,
    quotas: [{ metric: "calls", limit: 20, period: { kind: "lifetime" } }],
  });
  const grant = (uid: number, operation: string) => post(`/admin/users/${uid}/funding-sources`, { plan_id: template.id, operation_id: operation });
  const a1 = await grant(a.id, `a1-${suffix}`);
  const a2 = await grant(a.id, `a2-${suffix}`);
  const b1 = await grant(b.id, `b1-${suffix}`);
  const stopped = await request.delete(`${api}/admin/billing/funding-sources/${a2.id}`, auth);
  expect(stopped.ok()).toBeTruthy();
  const userA = await token(request, a.username, password);
  const userB = await token(request, b.username, password);
  const account = async (jwt: string) => (await (await request.get(`${api}/billing/account`, { headers: headers(jwt) })).json()) as BillingAccount;
  const wallet = (await account(userA)).wallet_funding_source_id;
  const adminWallet = (await account(admin)).wallet_funding_source_id;
  expect(wallet).toBeGreaterThan(0);
  expect(adminWallet).toBeGreaterThan(0);
  const day = new Date();
  day.setDate(day.getDate() - 2);
  day.setHours(0, 0, 0, 0);
  const start = Math.floor(day.getTime() / 1000);
  day.setDate(day.getDate() + 1);
  const end = Math.floor(day.getTime() / 1000);
  const rows = [
    [`a-one-${suffix}`, a.id, a1.id, `Original ${suffix}`, template.id, 0],
    [`a-two-${suffix}`, a.id, a2.id, packageName, template.id, 0],
    [`b-one-${suffix}`, b.id, b1.id, packageName, template.id, 0],
    [`a-wallet-${suffix}`, a.id, wallet, "钱包", 0, 0],
    [`old-zero-${suffix}`, a.id, 0, "", 0, 0],
    [`free-${suffix}`, a.id, 0, "", 0, 1],
  ];
  // 两类请求日志直接播种到明确指定的隔离库，测试不访问上游。
  execFileSync("python3", ["-c", `
import json, sqlite3, sys, time
db = sqlite3.connect(sys.argv[1], timeout=5)
assert db.execute("select role from database_layouts").fetchone() == ('log',)
with db:
    for label, user, source, name, plan, free in json.loads(sys.argv[2]):
        now = int(time.time()) - 2
        db.execute("insert into request_logs(request_id,user_id,funding_source_id,funding_source_name,plan_id,free,model_name,total_cost,status,created_at) values(?,?,?,?,?,?,?,?,?,?)", (label,user,source,name,plan,free,label,0,1,now))
        db.execute("insert into api_request_logs(request_id,user_id,funding_source_id,funding_source_name,plan_id,api_service_name,total_cost,status_code,created_at) values(?,?,?,?,?,?,?,?,?)", (label,user,source,name,plan,label,0,200,now))
    a, b, start, suffix = json.loads(sys.argv[3])
    for index, (user, status, duration) in enumerate([(a, 1, 120), (a, 0, 800), (b, 1, 20)]):
        db.execute("insert into request_logs(request_id,user_id,status,duration,created_at) values(?,?,?,?,?)", (f"scope-{suffix}-{index}",user,status,duration,start+3600))
`, fixtureLogDB!, JSON.stringify(rows), JSON.stringify([a.id, b.id, start, suffix])]);
  const shots = process.env.AIGW_BILLING_SCREENSHOTS;
  const screenshot = async (name: string) => {
    if (!shots) return;
    await mkdir(shots, { recursive: true });
    await page.screenshot({ path: `${shots}/funding-${name}.png`, animations: "disabled" });
  };
  const filters = () => page.getByRole("button", { name: /^Filters/ });
  const tableRow = (name: string) => page.getByRole("row").filter({ hasText: name });
  const menu = async (container: ReturnType<Page["locator"]>, destination: string) => {
    await container.getByRole("button", { name: "View logs" }).click();
    await page.getByRole("menuitem", { name: destination, exact: true }).click();
  };
  for (const [path, endpoint] of [["logs", "logs"], ["api-logs", "api-request-logs"]]) {
    await switchUser(page, admin, `/${path}/?plan_id=${template.id}&page_size=1&page=2`);
    await expect(page.getByRole("row")).toHaveCount(2);
    await expect(tableRow(`a-two-${suffix}`)).toBeVisible();
    await filters().click();
    await expect(page.getByRole("combobox", { name: "Funding source", exact: true })).toBeDisabled();
    await page.getByRole("combobox", { name: "Package template", exact: true }).click();
    await page.getByPlaceholder("Search…").fill(`#${template.id}`);
    await expect(page.getByRole("option", { name: `${packageName} #${template.id}` })).toBeVisible();
    await page.keyboard.press("Escape");
    await page.keyboard.press("Escape");
    await tableRow(`a-two-${suffix}`).getByRole("button", { name: `${packageName} #${a2.id}` }).click();
    await expect.poll(() => new URL(page.url()).searchParams.get("funding_source_id")).toBe(String(a2.id));
    expect(new URL(page.url()).searchParams.get("page")).toBeNull();
    expect(new URL(page.url()).searchParams.get("plan_id")).toBe(String(template.id));
    await expect(page.locator('[data-slot="data-table-expanded-content"]')).toHaveCount(0);
    await screenshot(`${path}-desktop`);
    await page.reload();
    await filters().click();
    await expect(page.getByRole("combobox", { name: "Funding source", exact: true })).toHaveText(`${packageName} #${a2.id}`);
    await page.getByRole("combobox", { name: "User", exact: true }).click();
    await page.getByPlaceholder("Search…").fill(b.username);
    await page.getByRole("option", { name: new RegExp(b.username) }).click();
    await expect.poll(() => new URL(page.url()).searchParams.get("user_id")).toBe(String(b.id));
    expect(new URL(page.url()).searchParams.get("funding_source_id")).toBeNull();
    await expect(tableRow(`b-one-${suffix}`)).toBeVisible();
    await switchUser(page, userA, `/${path}/?user_id=${b.id}&funding_source_id=${b1.id}`);
    await expect(tableRow(`b-one-${suffix}`)).toHaveCount(0);
    const spoofed = await request.get(`${api}/${endpoint}?user_id=${b.id}&funding_source_id=${b1.id}`, { headers: headers(userA) });
    expect((await spoofed.json()).total).toBe(0);
    const options = page.waitForResponse((response) => response.url().includes("/api/billing/funding-source-options"));
    await page.goto(`${web}/${path}/?funding_source_id=${a1.id}`);
    await expect(tableRow(`a-one-${suffix}`).getByRole("button", { name: `Original ${suffix} #${a1.id}` })).toBeVisible();
    await filters().click();
    await options;
    await expect(page.getByRole("combobox", { name: "Funding source", exact: true })).toHaveText(`${packageName} #${a1.id}`);
    await page.getByRole("combobox", { name: "Funding source", exact: true }).click();
    await page.getByPlaceholder("Search…").fill(`#${a2.id}`);
    await expect(page.getByRole("option", { name: `${packageName} #${a2.id}` })).toBeVisible();
    await page.keyboard.press("Escape");
    await page.keyboard.press("Escape");
    await page.route("**/api/billing/funding-source-options?*", (route) => route.fulfill({ status: 503, json: {} }));
    await page.reload();
    await filters().click();
    await page.getByRole("combobox", { name: "Funding source", exact: true }).click();
    await expect(page.getByText("Could not load options")).toBeVisible();
    await expect(tableRow(`a-one-${suffix}`)).toBeVisible();
    await page.keyboard.press("Escape");
    await page.getByRole("button", { name: "Clear", exact: true }).click();
    await expect.poll(() => new URL(page.url()).searchParams.get("funding_source_id")).toBeNull();
    await page.unroute("**/api/billing/funding-source-options?*");
    await expect(tableRow(`old-zero-${suffix}`).getByText("Unknown", { exact: true })).toBeVisible();
    if (path === "logs") await expect(tableRow(`free-${suffix}`).getByText("Free", { exact: true })).toBeVisible();
    await expect(tableRow(`a-wallet-${suffix}`).getByRole("button", { name: "Wallet", exact: true })).toBeVisible();
    await page.setViewportSize({ width: 390, height: 844 });
    await expect.poll(() => page.evaluate(() => document.documentElement.scrollWidth)).toBe(390);
    await screenshot(`${path}-mobile`);
    await page.setViewportSize({ width: 1280, height: 720 });
  }
  await switchUser(page, userA, "/billing/");
  await page.getByRole("tab", { name: "Account overview" }).click();
  await menu(page.getByRole("region", { name: "Wallet" }), "Usage logs");
  await expect.poll(() => new URL(page.url()).searchParams.get("funding_source_id")).toBe(String(wallet));
  expect(new URL(page.url()).searchParams.get("user_id")).toBeNull();
  await switchUser(page, userA, "/billing/");
  await page.getByRole("tab", { name: "Account overview" }).click();
  await menu(page.getByRole("region", { name: "Package history" }).getByRole("row").filter({ hasText: packageName }).first(), "API logs");
  await expect.poll(() => new URL(page.url()).pathname).toBe("/api-logs/");
  await page.evaluate((jwt) => {
    const oldValue = localStorage.getItem("token");
    localStorage.setItem("token", jwt);
    window.dispatchEvent(new StorageEvent("storage", { key: "token", oldValue, newValue: jwt }));
  }, userB);
  await expect(tableRow(`a-two-${suffix}`)).toHaveCount(0);
  await expect(tableRow(`a-one-${suffix}`)).toHaveCount(0);
  await switchUser(page, admin, "/billing/");
  await page.getByRole("tab", { name: "Account overview" }).click();
  await menu(page.getByRole("region", { name: "Wallet" }), "API logs");
  await expect.poll(() => new URL(page.url()).searchParams.get("funding_source_id")).toBe(String(adminWallet));
  expect(new URL(page.url()).searchParams.get("user_id")).toBeTruthy();
  await switchUser(page, admin, "/users/");
  await page.getByRole("row").filter({ has: page.getByText(a.username, { exact: true }) }).click();
  await menu(page.getByRole("article", { name: packageName, exact: true }).filter({ hasText: "Expired" }), "Usage logs");
  await expect.poll(() => new URL(page.url()).searchParams.get("user_id")).toBe(String(a.id));
  expect(new URL(page.url()).searchParams.get("funding_source_id")).toBe(String(a2.id));

  // 同一个页面与 QueryClient 上切换登录身份；固定日期不变。
  const range = `start=${start}&end=${end}`;
  const statsPath = `/logs/insights?${range}`;
  const adminStatsResponse = await request.get(`${api}${statsPath}`, auth);
  expect(adminStatsResponse.ok(), await adminStatsResponse.text()).toBeTruthy();
  const adminStats = (await adminStatsResponse.json()).totals;
  expect(Number(adminStats.total)).toBeGreaterThan(2);
  await switchUser(page, admin, `/logs/?${range}`);
  const metric = (label: string) => page.locator('[data-slot="card"]').filter({ has: page.getByText(label, { exact: true }) }).locator("div.tabular-nums");
  await expect(metric("Total")).toHaveText(Number(adminStats.total).toLocaleString("en-US"));
  await screenshot("insights-admin");
  for (const [jwt, total, failed, duration] of [[userA, 2, 1, 120], [userB, 1, 0, 20]] as const) {
    let release!: () => void;
    const ready = new Promise<void>((resolve) => { release = resolve; });
    const routePattern = `**/api${statsPath}`;
    await page.route(routePattern, async (route) => { await ready; await route.continue(); });
    const stats = page.waitForResponse((response) => response.url().endsWith(`/api${statsPath}`));
    try {
      await page.evaluate((jwt) => {
        const oldValue = localStorage.getItem("token");
        localStorage.setItem("token", jwt);
        window.dispatchEvent(new StorageEvent("storage", { key: "token", oldValue, newValue: jwt }));
      }, jwt);
      await expect(metric("Total")).toHaveText("0");
    } finally {
      release();
    }
    const response = await stats;
    expect(response.ok()).toBeTruthy();
    expect((await response.json()).totals).toMatchObject({ total, failed, p95_ms: duration, slowest_ms: duration });
    await expect(metric("Total")).toHaveText(String(total));
    await expect(metric("Failed")).toHaveText(String(failed));
    await expect(metric("P95")).toHaveText(`${duration}ms`);
    await expect(metric("Slowest")).toHaveText(`${duration}ms`);
    expect(new URL(page.url()).search).toBe(`?${range}`);
    await page.unroute(routePattern);
  }
  await screenshot("insights-user-b");
});
