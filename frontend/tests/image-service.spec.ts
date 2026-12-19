import { expect, test, type Page } from "@playwright/test";

async function signIn(page: Page) {
  expect((await page.request.post("/api/login", { data: { user: "ui-test", pass: "fixture-password" } })).status()).toBe(200);
  await expect.poll(async () => (await (await page.request.get("/api/photos?limit=1")).json()).total, { timeout: 60_000 }).toBe(58);
}

test("v1 derivatives stay private and cross-site shares can read the signed original", async ({ page, browser }) => {
  const base = "http://127.0.0.1:18092";
  expect((await page.request.post("/api/login", { data: { user: "ui-test", pass: "fixture-password" } })).status()).toBe(200);
  await expect.poll(async () => {
    const result = await (await page.request.get("/api/photos?album=.&limit=20")).json();
    return result.photos.some((item: { name: string }) => item.name === "wide.jpg");
  }, { timeout: 60_000 }).toBe(true);
  const result = await (await page.request.get("/api/photos?album=.&limit=20")).json();
  const p = result.photos.find((item: { name: string }) => item.name === "wide.jpg");
  expect(p.thumb).toMatch(/^\/thumb\/sha256\/[0-9a-f]{2}\/[0-9a-f]{64}\.webp$/);
  const guest = await browser.newContext();
  try {
    expect((await guest.request.get(base + p.thumb)).status()).toBe(401);
    expect((await guest.request.get(base + p.thumb.replace("/thumb/", "/media/"))).status()).toBe(404);
    const thumb = await page.request.get(p.thumb);
    expect(thumb.headers()["content-type"]).toBe("image/webp");
    expect((await page.request.get(p.thumb, { headers: { "If-None-Match": thumb.headers().etag } })).status()).toBe(304);
    const privateImage = await page.request.get(p.src, { maxRedirects: 0 });
    expect(privateImage.status()).toBe(302);
    expect(new URL(privateImage.headers().location).searchParams.get("X-Amz-Expires")).toBe("86400");

    const endpoint = "/api/photos/" + p.id + "/share";
    const initial = await (await page.request.get(endpoint)).json();
    const share = await (await page.request.post(endpoint, { data: { version: initial.version, generation: initial.generation } })).json();
    try {
      const link = base + share.path;
      const first = await guest.request.get(link, { maxRedirects: 0 });
      expect(first.status()).toBe(302);
      expect(first.headers()["cache-control"]).toBe("no-store");
      expect(new URL(first.headers().location).searchParams.get("X-Amz-Expires")).toBe("300");
      const external = await guest.newPage();
      const origin = "http://127.0.0.1:18095";
      await external.goto(origin + "/");
      const seen = await external.evaluate(async url => {
        const get = await fetch(url, { credentials: "omit" });
        const tag = get.headers.get("etag")!;
        const head = await fetch(url, { method: "HEAD", credentials: "omit" });
        const range = await fetch(url, { headers: { Range: "bytes=0-15" }, credentials: "omit" });
        const original = new Image();
        original.crossOrigin = "anonymous";
        await new Promise<void>((resolve, reject) => {
          original.onload = () => resolve();
          original.onerror = () => reject(new Error("cross-origin image failed"));
          original.src = url;
        });
        const canvas = document.createElement("canvas");
        const ctx = canvas.getContext("2d")!;
        ctx.drawImage(original, 0, 0);
        const readable = ctx.getImageData(0, 0, 1, 1).data.length === 4;
        const conditional = await fetch(url, { headers: { "If-None-Match": tag }, credentials: "omit" });
        return {
          get: get.status, head: head.status, headBytes: (await head.arrayBuffer()).byteLength,
          range: range.status, rangeBytes: (await range.arrayBuffer()).byteLength, readable,
          conditional: conditional.status, policy: get.headers.get("cache-control"),
          part: range.headers.get("content-range")?.startsWith("bytes 0-15/"), tagged: !!tag,
        };
      }, link);
      expect(seen).toEqual({ get: 200, head: 200, headBytes: 0, range: 206, rangeBytes: 16, readable: true, conditional: 304, policy: "no-store", part: true, tagged: true });
      // After two sites the browser no longer says which page is asking. The
      // check of the storage settings asks with the same Origin.
      const origins: (string | null)[] = await (await page.request.get("http://127.0.0.1:18093/origins")).json();
      expect(origins).toContain("null");
      expect(origins).not.toContain(origin);
    } finally {
      expect((await page.request.delete(endpoint, { data: { version: share.version, generation: share.generation } })).status()).toBe(200);
      expect((await guest.request.get(base + share.path, { maxRedirects: 0 })).status()).toBe(404);
    }
  } finally {
    await guest.close();
  }
});

test("a storage only the album may read is refused, as other websites could not show shared originals", async ({ page, browser }) => {
  await signIn(page);
  const object = "http://127.0.0.1:18093/album-only/wide.jpg?X-Amz-Credential=test-ak/fixture";
  const readable = (url: string) => fetch(url).then(response => response.status, () => "blocked");
  await page.goto("/?view=settings&tab=storage");
  expect(await page.evaluate(readable, object)).toBe(200);
  const guest = await browser.newContext();
  try {
    const external = await guest.newPage();
    await external.goto("http://127.0.0.1:18095/");
    expect(await external.evaluate(readable, object)).toBe("blocked");
    expect(await external.evaluate(readable, object.replace("album-only", "gallery"))).toBe(200);
  } finally {
    await guest.close();
  }
  await page.locator("#s3-add").click();
  await page.locator("#s3-name").fill("只给相册");
  await page.locator("#s3-endpoint").fill("http://127.0.0.1:18093");
  await page.locator("#s3-bucket").fill("album-only");
  await page.locator("#s3-accessKey").fill("test-ak");
  await page.locator("#s3-secretKey").fill("test-sk");
  await page.locator("#s3-save").click();
  await expect(page.locator("#s3-msg")).toContainText("其他网站打不开分享的原图");
  await expect(page.locator("#s3-form")).toBeVisible();
  const settings = await (await page.request.get("/api/settings")).json();
  expect(settings.storages.map((storage: { bucket: string }) => storage.bucket)).not.toContain("album-only");
});

// failingThumbnail answers the first thumbnail the page asks for with 503
// until told otherwise, and counts what the card sends.
async function failingThumbnail(page: Page, recovers: (request: number) => boolean) {
  const seen = { path: "", thumbs: 0, queries: 0 };
  await page.route("**/thumb/**", route => {
    const path = new URL(route.request().url()).pathname;
    seen.path ||= path;
    if (path !== seen.path || recovers(++seen.thumbs)) return route.continue();
    return route.fulfill({ status: 503, headers: { "Cache-Control": "no-store" }, body: "thumbnail temporarily unavailable" });
  });
  page.on("request", request => { if (request.url().includes("/api/photos?first=")) seen.queries++; });
  return seen;
}

test("a thumbnail that fails for a moment appears by itself at the same address", async ({ page }) => {
  await signIn(page);
  const seen = await failingThumbnail(page, request => request > 2);
  await page.goto("/");
  const missing = page.locator(".photo-thumbnail-placeholder");
  await expect(missing).toHaveCount(1);
  const card = page.locator(".sheet").filter({ has: missing });
  const id = await card.getAttribute("data-id");
  // 1.5 s and 4 s later; the second one succeeds.
  const image = page.locator(`.sheet[data-id="${id}"] img`);
  await expect.poll(() => image.evaluateAll(nodes => (nodes[0] as HTMLImageElement | undefined)?.naturalWidth ?? 0), { timeout: 20_000 }).toBeGreaterThan(0);
  await expect(missing).toHaveCount(0);
  expect(new URL(await image.evaluate(node => (node as HTMLImageElement).src)).pathname).toBe(seen.path);
  expect(seen.thumbs).toBe(3);
});

test("a thumbnail that moved is shown at its new address at once", async ({ page }) => {
  await signIn(page);
  const seen = await failingThumbnail(page, () => false);
  const other = (await (await page.request.get("/api/photos?album=.&limit=20")).json()).photos.find((item: { name: string }) => item.name === "wide.jpg").thumb + "?moved";
  await page.route("**/api/photos?first=*", async route => {
    const data = await (await route.fetch()).json();
    data.photos[0].thumb = other;
    await route.fulfill({ json: data });
  });
  await page.goto("/");
  const moved = page.locator(`.sheet img[src="${other}"]`);
  await expect.poll(() => moved.evaluateAll(nodes => (nodes[0] as HTMLImageElement | undefined)?.naturalWidth ?? 0)).toBeGreaterThan(0);
  expect(seen).toMatchObject({ thumbs: 1, queries: 1 });
});

test("thumbnail retries end, and leaving the gallery stops them", async ({ page }) => {
  await signIn(page);
  await page.clock.install();
  const seen = await failingThumbnail(page, () => false);
  await page.goto("/");
  const missing = page.locator(".photo-thumbnail-placeholder");
  await expect(missing).toHaveCount(1);
  await expect.poll(() => seen.queries).toBe(1);
  for (const [wait, requests] of [[1_500, 2], [4_000, 3], [10_000, 4], [20_000, 5]]) {
    await expect(missing).toHaveCount(1);
    // The card sets its timer once the failure is shown.
    await expect.poll(async () => { await page.clock.runFor(wait); return seen.thumbs; }).toBe(requests);
  }
  await expect(missing).toHaveCount(1);
  await page.clock.runFor(300_000);
  expect(seen).toMatchObject({ thumbs: 5, queries: 5 });

  Object.assign(seen, { path: "", thumbs: 0, queries: 0 }); // another order, another first photo
  await page.reload();
  await expect.poll(() => seen.queries).toBe(1);
  await expect(missing).toHaveCount(1);
  await page.locator("#nav-settings").click();
  await expect(page.locator("#page-title")).toHaveText("设置");
  await page.clock.runFor(300_000);
  expect(seen).toMatchObject({ thumbs: 1, queries: 1 });
});
