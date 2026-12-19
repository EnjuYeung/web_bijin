"use client";

import { useEffect, useState } from "react";
import { Images } from "lucide-react";
import { api, type Photo, type PhotoPage } from "@/lib/api";

// Waits before each new request for a thumbnail that did not load. The storage
// or the rebuild behind it may need a moment, and the address often stays the
// same, so the same address is asked for again. After the last one the card
// keeps the placeholder; it still opens the original.
const retryDelays = [1_500, 4_000, 10_000, 20_000];

export function PhotoThumbnail({ photo, lazy = false }: { photo: Photo; lazy?: boolean }) {
  const [shown, setShown] = useState({ source: photo.thumb, attempt: 0, failed: false });
  const { source, attempt, failed } = shown;

  useEffect(() => {
    if (!failed) return;
    const leaving = new AbortController();
    let timer: ReturnType<typeof setTimeout> | undefined;
    // The address may have changed since the page was loaded. Undefined means
    // the photo is gone; a query that fails leaves the known address.
    const latest = async () => {
      try {
        const query = new URLSearchParams({ first: String(photo.id), limit: "1" });
        const data = await api<PhotoPage>("/api/photos?" + query, { signal: leaving.signal });
        return data.photos.find(item => item.id === photo.id)?.thumb;
      } catch {
        return source;
      }
    };
    const request = (address: string) => setShown({ source: address, attempt: attempt + 1, failed: false });
    const recover = async () => {
      if (attempt === 0) {
        const address = await latest();
        if (leaving.signal.aborted || !address) return;
        if (address !== source) return request(address);
      }
      if (attempt >= retryDelays.length) return;
      timer = setTimeout(async () => {
        const address = await latest();
        if (!leaving.signal.aborted && address) request(address);
      }, retryDelays[attempt]);
    };
    void recover();
    return () => { leaving.abort(); clearTimeout(timer); };
  }, [attempt, failed, photo.id, source]);

  if (failed) return <span className="photo-thumbnail-placeholder" aria-label="缩略图暂不可用"><Images aria-hidden="true" /></span>;
  return <img key={attempt} src={source} width={photo.w} height={photo.h} alt="" loading={lazy ? "lazy" : undefined} decoding="async" onError={() => setShown(previous => ({ ...previous, failed: true }))} />;
}
