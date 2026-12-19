import { expect, test } from "@playwright/test";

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
        };
      }, link);
      expect(seen).toEqual({ get: 200, head: 200, headBytes: 0, range: 206, rangeBytes: 16, readable: true, conditional: 304, policy: "no-store" });
    } finally {
      expect((await page.request.delete(endpoint, { data: { version: share.version, generation: share.generation } })).status()).toBe(200);
      expect((await guest.request.get(base + share.path, { maxRedirects: 0 })).status()).toBe(404);
    }
  } finally {
    await guest.close();
  }
});
