"use client";

import { useRef, useState } from "react";
import { Images } from "lucide-react";
import { api, type Photo, type PhotoPage } from "@/lib/api";

export function PhotoThumbnail({ photo, lazy = false }: { photo: Photo; lazy?: boolean }) {
  const [source, setSource] = useState(photo.thumb);
  const [unavailable, setUnavailable] = useState(false);
  const tried = useRef(false);

  async function refresh() {
    setUnavailable(true);
    if (tried.current) return;
    tried.current = true;
    try {
      const query = new URLSearchParams({ first: String(photo.id), limit: "1" });
      const data = await api<PhotoPage>("/api/photos?" + query);
      const latest = data.photos.find(item => item.id === photo.id);
      if (latest && latest.thumb !== source) {
        setSource(latest.thumb);
        setUnavailable(false);
      }
    } catch {
      // The card still opens the original, which has its own retry control.
    }
  }

  if (unavailable) return <span className="photo-thumbnail-placeholder" aria-label="缩略图暂不可用"><Images aria-hidden="true" /></span>;
  return <img src={source} width={photo.w} height={photo.h} alt="" loading={lazy ? "lazy" : undefined} decoding="async" onError={refresh} />;
}
