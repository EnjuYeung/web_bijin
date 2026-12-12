import { test, expect, type Page, type Route } from "@playwright/test";

// Fixes from the 2026-12-12 review: going back or to the previous photo while
// the next page loads, opening a 大图地址 without paging through the gallery,
// and failure reasons beyond the first 50 of a batch task.
type Listed = { id: number; src: string };

async function signedIn(page: Page) {
  expect((await page.request.post("/api/login", { data: { user: "ui-test", pass: "fixture-password" } })).status()).toBe(200);
  await expect.poll(async () => {
    const data = await (await page.request.get("/api/photos?limit=1")).json(); return !data.status.scanning && !data.status.queued;
  }, { timeout: 60_000 }).toBe(true);
}
// Holds every later page of the photo list until released.
function holdLaterPages(page: Page) {
  let release!: () => void;
  const held = new Promise<void>(resolve => { release = resolve; });
  const routed = page.route(/\/api\/photos\?.*after=/, async (route: Route) => { await held; await route.continue(); });
  return { routed, release };
}
async function galleryWithFirstPage(page: Page): Promise<Listed[]> {
  const first = page.waitForResponse(r => r.url().includes("/api/photos?") && !r.url().includes("after="));
  await page.goto("/");
  return (await (await first).json()).photos;
}
const errors: string[] = [];
test.beforeEach(async ({ page }) => {
  errors.length = 0; page.on("pageerror", e => errors.push(e.message));
  await signedIn(page);
});
test.afterEach(() => { expect(errors).toEqual([]); });

test("01 going back while the next page loads does not reopen a photo", async ({ page }) => {
  const { routed, release } = holdLaterPages(page); await routed;
  const photos = await galleryWithFirstPage(page);
  expect(photos).toHaveLength(40);
  await page.evaluate(id => { location.hash = "#p/" + id; }, photos[39].id);
  await expect(page.getByRole("dialog")).toBeVisible();
  await page.locator("#lb-next").click();
  await page.goBack();
  await expect(page.getByRole("dialog")).toHaveCount(0);
  const later = page.waitForResponse(/after=/);
  release(); await later;
  await page.waitForTimeout(800);
  await expect(page.getByRole("dialog")).toHaveCount(0);
  await expect(page).toHaveURL("http://127.0.0.1:18092/");
});

test("02 previous while the next page loads stays on the previous photo", async ({ page }) => {
  const { routed, release } = holdLaterPages(page); await routed;
  const photos = await galleryWithFirstPage(page);
  await page.evaluate(id => { location.hash = "#p/" + id; }, photos[39].id);
  await expect(page.locator("#lb-img")).toHaveAttribute("src", photos[39].src);
  await page.locator("#lb-next").click();
  await page.locator("#lb-prev").click();
  await expect(page.locator("#lb-img")).toHaveAttribute("src", photos[38].src);
  const later = page.waitForResponse(/after=/);
  release(); await later;
  await page.waitForTimeout(800);
  await expect(page.locator("#lb-img")).toHaveAttribute("src", photos[38].src);
  // Next from the last loaded photo still moves on once its page is in.
  await page.evaluate(id => { location.hash = "#p/" + id; }, photos[39].id);
  await page.locator("#lb-next").click();
  await expect(page.locator("#lb-img")).not.toHaveAttribute("src", photos[39].src);
});

test("03 an opened 大图地址 leads the gallery; a missing one says so without reading later pages", async ({ page }) => {
  const all: Listed[] = (await (await page.request.get("/api/photos?limit=100")).json()).photos;
  const target = all[all.length - 1].id;
  const lists: string[] = [];
  page.on("request", r => { if (r.url().includes("/api/photos?")) lists.push(r.url()); });
  const { routed, release } = holdLaterPages(page); await routed;
  await page.goto("/#p/" + target);
  await expect(page.getByRole("dialog")).toBeVisible();
  expect(lists[0]).toContain("first=" + target);
  await expect(page.locator("#lb-prev")).toBeDisabled();
  await page.locator("#lb-close").click();
  await expect(page.getByRole("dialog")).toHaveCount(0);
  await expect(page.locator(".sheet").first()).toHaveAttribute("data-id", String(target));

  // Later pages stay held, so each answer below can only come from a first page.
  await page.goto("about:blank");
  const firstPage = page.waitForResponse(r => r.url().includes("first=999999"));
  await page.goto("/#p/999999");
  const shown: number[] = (await (await firstPage).json()).photos.map((p: Listed) => p.id);
  await expect(page.getByText("找不到这张照片，它可能已经移走。可以继续浏览其他照片。")).toBeVisible();
  await expect(page.getByRole("dialog")).toHaveCount(0);
  // An address opened inside the page starts the list over with that photo in front.
  const unloaded = all.find(p => !shown.includes(p.id))!.id;
  const restarted = page.waitForResponse(r => r.url().includes("first=" + unloaded));
  await page.evaluate(id => { location.hash = "#p/" + id; }, unloaded);
  await restarted;
  await expect(page.getByRole("dialog")).toBeVisible();
  await expect(page.locator("#lb-prev")).toBeDisabled();
  release();
});

test("04 failure reasons beyond the first 50 can be shown", async ({ page }) => {
  const chosen = ["batch", "misc"];
  const prepared = await (await page.request.post("/api/share-batches/prepare", { data: { mode: "open", albums: chosen } })).json();
  expect((await page.request.post(`/api/share-batches/${prepared.id}/start`, { data: { revision: prepared.revision } })).status()).toBe(200);
  await expect.poll(async () => (await (await page.request.get(`/api/share-batches/${prepared.id}`)).json()).status).toBe("completed");
  // Present the finished task as if every photo had failed.
  await page.route(`**/api/share-batches/${prepared.id}`, async route => {
    const response = await route.fetch(); const task = await response.json();
    task.items = task.items.map((item: { status: string }, i: number) => ({ ...item, status: "failed", error: "原因 " + (i + 1), path: "" }));
    task.failed = task.items.length; task.succeeded = 0;
    await route.fulfill({ response, json: task });
  });
  try {
    await page.goto("/?view=albums");
    const toggle = page.getByRole("button", { name: "管理分享", exact: true });
    await toggle.click(); await expect(toggle).toHaveAttribute("aria-pressed", "true");
    await page.getByRole("button", { name: "查看最近的批量任务", exact: true }).click();
    const result = page.locator(".batch-result");
    await result.getByText(/53 张处理失败，查看原因/).click();
    await expect(result.locator("details li")).toHaveCount(50);
    await result.getByRole("button", { name: "显示更多（还有 3 项）" }).click();
    await expect(result.locator("details li")).toHaveCount(53);
    await expect(result.locator("details li").last()).toContainText("原因 53");
    await expect(result.getByRole("button", { name: /显示更多/ })).toHaveCount(0);
  } finally {
    await page.unroute(`**/api/share-batches/${prepared.id}`);
    const stop = await (await page.request.post("/api/share-batches/prepare", { data: { mode: "stop", albums: chosen } })).json();
    await page.request.post(`/api/share-batches/${stop.id}/start`, { data: { revision: stop.revision } });
    await expect.poll(async () => (await (await page.request.get(`/api/share-batches/${stop.id}`)).json()).status).toBe("completed");
  }
});
