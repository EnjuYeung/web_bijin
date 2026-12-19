"use client";

import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { ChevronLeft, ChevronRight, Images, Info, RefreshCw, X } from "lucide-react";
import { api, humanSize, photoDate, type Photo, type PhotoPage } from "@/lib/api";
import { Button } from "@/components/ui/button";
import { Dialog, DialogClose, DialogContent, DialogDescription, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { Alert, AlertDescription, AlertTitle } from "@/components/ui/alert";
import { Empty, EmptyDescription, EmptyHeader, EmptyMedia, EmptyTitle } from "@/components/ui/empty";
import { GallerySkeleton } from "@/components/gallery-skeleton";
import { PhotoThumbnail } from "@/components/photo-thumbnail";
import { PhotoSharing } from "@/components/photo-sharing";
import { BatchSharing } from "@/components/batch-sharing";
import { Checkbox } from "@/components/ui/checkbox";
import { Field, FieldLabel } from "@/components/ui/field";
import { onSharingChanged } from "@/lib/sharing";

function photoHash() { const match = /^#p\/(\d+)$/.exec(location.hash); return match ? Number(match[1]) : null; }

function PhotoAlbumLink({ path }: { path: string }) {
  const folders = path.split("/").slice(0, -1);
  const id = folders.join("/") || ".";
  const name = folders.at(-1) || "根目录";
  return <a href={"/?album=" + encodeURIComponent(id)} title={id === "." ? name : id}>{name}</a>;
}

export function PhotoGallery({ album, sharing, onCount, onTitle }: { album: string | null; sharing: boolean; onCount: (total: number) => void; onTitle: (title: string) => void }) {
  const [sharingRevision, setSharingRevision] = useState(0);
  // Only an album page with 管理分享 open can show shared photos alone. This
  // renders in the browser only, so the address is read before the first load.
  const [sharedOnly, setSharedOnly] = useState(() => sharing && new URLSearchParams(location.search).get("shared") === "1");
  // A finished batch task changes which photos are shared: reload the shared
  // list, after the open photo closes. The viewer's own copy and stop are
  // already reflected in the list (see onStopped below).
  const stale = useRef(false);
  useEffect(() => onSharingChanged(source => {
    if (source === "photo") return;
    if (photoHash()) stale.current = true;
    else setSharingRevision(n => n + 1);
  }), []);
  const closed = useCallback(() => {
    if (!stale.current) return;
    stale.current = false;
    setSharingRevision(n => n + 1);
  }, []);
  function showShared(checked: boolean) {
    setSharedOnly(checked);
    const url = new URL(location.href);
    if (checked) url.searchParams.set("shared", "1"); else url.searchParams.delete("shared");
    history.replaceState(history.state, "", url);
  }
  // A hidden filter would silently keep photos out of view.
  useEffect(() => { if (!sharing && sharedOnly) showShared(false); }, [sharing, sharedOnly]);
  return <>
    {sharing && <div id="sharing-panel" className="sharing-panel">
      <BatchSharing albums={album === null ? [] : [album]} />
      <Field orientation="horizontal" className="sharing-check"><Checkbox id="shared-only" checked={sharedOnly} onCheckedChange={showShared} /><FieldLabel htmlFor="shared-only">只看已分享</FieldLabel></Field>
    </div>}
    <Gallery key={`${album ?? "all"}:${sharedOnly}:${sharedOnly ? sharingRevision : 0}`} album={album} sharedOnly={sharedOnly} onCount={onCount} onTitle={onTitle} onClosed={closed} />
  </>;
}

function Gallery({ album, sharedOnly, onCount, onTitle, onClosed }: {
  album: string | null; sharedOnly: boolean; onCount: (total: number) => void; onTitle: (title: string) => void;
  // Called once a photo has closed and its #p/ address is gone.
  onClosed: () => void;
}) {
  const closed = useRef(onClosed);
  closed.current = onClosed;
  const [photos, setPhotos] = useState<Photo[]>([]);
  const [loaded, setLoaded] = useState(false);
  const [notice, setNotice] = useState("");
  const [error, setError] = useState("");
  const [width, setWidth] = useState(0);
  const [viewport, setViewport] = useState({ y: 0, h: 800, top: 80 });
  const [activeID, setActiveID] = useState<number | null>(null);
  const [previewID, setPreviewID] = useState<number | null>(null);
  const [infoOpen, setInfoOpen] = useState(true);
  const grid = useRef<HTMLDivElement>(null);
  const trigger = useRef<HTMLButtonElement | null>(null);
  const scroll = useRef(0);
  const touch = useRef({ x: 0, until: 0 });
  // "Next" on the last loaded photo waits for the next page. The wait belongs
  // to that photo: moving, going back or closing ends it.
  const pendingStep = useRef<number | null>(null);
  // The photo of an opened 大图地址 leads the first page; once that page is
  // in, a photo missing from it is gone, and no further pages are searched.
  const lead = useRef({ id: photoHash(), checked: false });
  const total = useRef(0);
  const paging = useRef({ next: "", seed: "", busy: false, done: false, controller: null as AbortController | null });

  const loadMore = useCallback(async () => {
    const state = paging.current;
    if (state.busy || state.done) return;
    state.busy = true;
    const controller = new AbortController();
    state.controller = controller;
    setError("");
    try {
      const query = new URLSearchParams({ limit: "40" });
      if (state.seed) query.set("seed", state.seed);
      if (state.next) query.set("after", state.next);
      if (album !== null) query.set("album", album);
      if (sharedOnly) query.set("shared", "1");
      const first = !state.seed && !lead.current.checked ? lead.current.id : null;
      if (first !== null) query.set("first", String(first));
      const data = await api<PhotoPage>("/api/photos?" + query, { signal: controller.signal });
      if (controller.signal.aborted) return;
      state.seed = data.seed;
      state.next = data.next || "";
      state.done = !state.next;
      if (first !== null) lead.current.checked = true;
      setPhotos(previous => { const ids = new Set(previous.map(photo => photo.id)); return [...previous, ...data.photos.filter(photo => !ids.has(photo.id))]; });
      onCount(data.total);
      total.current = data.total;
      if (data.album?.name) onTitle(data.album.name);
      setNotice(data.status.scanning ? "正在整理新照片，完成后刷新即可查看。" : "");
      setLoaded(true);
    } catch (err) {
      if (!controller.signal.aborted) { pendingStep.current = null; setError(err instanceof Error ? err.message : "暂时连不上相册服务。"); }
    } finally { if (state.controller === controller) state.busy = false; }
  }, [album, sharedOnly, onCount, onTitle]);
  // A photo opened later by address and not loaded yet starts the list over
  // with it in front, instead of reading page after page to find it.
  const restart = useCallback((id: number) => {
    paging.current.controller?.abort();
    paging.current = { next: "", seed: "", busy: false, done: false, controller: null };
    lead.current = { id, checked: false };
    pendingStep.current = null;
    setPhotos([]);
    setLoaded(false);
    loadMore();
  }, [loadMore]);

  useEffect(() => { loadMore(); return () => { paging.current.controller?.abort(); paging.current.busy = false; }; }, [loadMore]);
  useEffect(() => {
    if (!grid.current) return;
    let frame = 0;
    const measure = () => {
      cancelAnimationFrame(frame);
      frame = requestAnimationFrame(() => {
        if (!grid.current) return;
        setWidth(grid.current.clientWidth);
        setViewport({ y: scrollY, h: innerHeight, top: grid.current.getBoundingClientRect().top + scrollY });
      });
    };
    const observer = new ResizeObserver(measure);
    observer.observe(grid.current);
    addEventListener("scroll", measure, { passive: true });
    addEventListener("resize", measure);
    measure();
    return () => { observer.disconnect(); cancelAnimationFrame(frame); removeEventListener("scroll", measure); removeEventListener("resize", measure); };
  }, []);

  const masonry = useMemo(() => {
    const columns = width < 560 ? 2 : width < 900 ? 3 : 4;
    const cardWidth = Math.max(0, (width - 8 * (columns - 1)) / columns);
    const heights = Array<number>(columns).fill(0);
    const positions = photos.map(photo => {
      const column = heights.indexOf(Math.min(...heights));
      const height = photo.w > 0 ? cardWidth * photo.h / photo.w : cardWidth;
      const position = { photo, x: column * (cardWidth + 8), y: heights[column], w: cardWidth, h: height };
      heights[column] += height + 8;
      return position;
    });
    return { positions, height: Math.max(0, ...heights) - (photos.length ? 8 : 0) };
  }, [photos, width]);
  const visible = masonry.positions.filter(item => item.y + item.h + viewport.top >= viewport.y - viewport.h && item.y + viewport.top <= viewport.y + viewport.h * 2);
  const selected = photos.find(photo => photo.id === activeID);
  const preview = selected || photos.find(photo => photo.id === previewID);
  const selectedIndex = photos.findIndex(photo => photo.id === activeID);

  useEffect(() => {
    const last = masonry.positions[masonry.positions.length - 1];
    if (last && last.y + viewport.top < viewport.y + viewport.h * 3) loadMore();
    if (activeID && !selected && loaded) {
      if (lead.current.id === activeID && lead.current.checked) setNotice("找不到这张照片，它可能已经移走。可以继续浏览其他照片。");
      else restart(activeID);
    }
  }, [masonry, viewport, activeID, selected, loaded, loadMore, restart]);

  const closePhoto = useCallback(() => {
    if (activeID === null) return;
    setActiveID(null);
    // Going back ends in popstate, which sync() handles; replacing fires nothing.
    if (history.state?.bijinPhoto) history.back();
    else { history.replaceState(null, "", location.pathname + location.search); closed.current(); }
  }, [activeID]);
  const openPhoto = useCallback((photo: Photo, button?: HTMLButtonElement, replace = false) => {
    if (button) {
      trigger.current = button;
      scroll.current = scrollY;
      setInfoOpen(matchMedia("(min-width:720px)").matches);
    }
    const state = { bijinPhoto: true, y: scroll.current };
    if (replace) history.replaceState(state, "", "#p/" + photo.id);
    else history.pushState(state, "", "#p/" + photo.id);
    setActiveID(photo.id);
    setPreviewID(photo.id);
  }, []);
  const step = useCallback((delta: number) => {
    pendingStep.current = null;
    const target = photos[selectedIndex + delta];
    if (target) openPhoto(target, undefined, true);
    else if (delta > 0 && activeID !== null && !paging.current.done) { pendingStep.current = activeID; loadMore(); }
  }, [photos, selectedIndex, activeID, openPhoto, loadMore]);
  useEffect(() => {
    const from = pendingStep.current;
    if (from === null) return;
    const target = photos[selectedIndex + 1];
    if (from !== activeID) pendingStep.current = null;
    else if (target) { pendingStep.current = null; openPhoto(target, undefined, true); }
    else if (paging.current.done) pendingStep.current = null;
  }, [photos, selectedIndex, activeID, openPhoto]);
  useEffect(() => {
    const sync = () => {
      const id = photoHash();
      setActiveID(id);
      if (id) { setPreviewID(id); setInfoOpen(matchMedia("(min-width:720px)").matches); }
      if (!id) { requestAnimationFrame(() => scrollTo(0, history.state?.y ?? scroll.current)); closed.current(); }
    };
    sync();
    addEventListener("popstate", sync);
    addEventListener("hashchange", sync);
    return () => { removeEventListener("popstate", sync); removeEventListener("hashchange", sync); };
  }, []);

  return <Dialog open={!!selected} onOpenChange={open => { if (!open) closePhoto(); }}>
    {error && <Alert variant="destructive"><AlertTitle>照片暂时读不出来</AlertTitle><AlertDescription>{error}<Button variant="outline" onClick={loadMore}><RefreshCw data-icon="inline-start" aria-hidden="true" />重试</Button></AlertDescription></Alert>}
    {notice && <p className="note" role="status">{notice}</p>}
    {!loaded && !error && <GallerySkeleton />}
    {loaded && !photos.length && <Empty><EmptyHeader><EmptyMedia variant="icon"><Images aria-hidden="true" /></EmptyMedia><EmptyTitle>{sharedOnly ? "还没有分享的照片" : "还没有照片"}</EmptyTitle><EmptyDescription>{sharedOnly ? "在大图中复制分享链接后，可在这里找到并停止分享。" : "从对象存储添加照片，扫描后就能在这里浏览。"}</EmptyDescription></EmptyHeader></Empty>}
    <div id="grid" className="photo-grid" ref={grid} style={{ height: Math.max(0, masonry.height) }}>
      {visible.map(({ photo, x, y, w, h }) => <button key={photo.id} className="sheet" data-id={photo.id} type="button" aria-label={photo.title || photo.name} style={{ transform: `translate(${x}px,${y}px)`, width: w, height: h }} onClick={event => openPhoto(photo, event.currentTarget)}>
        <PhotoThumbnail key={photo.thumb} photo={photo} />
        <span className="sheet-meta"><strong>{photo.title || photo.name}</strong><span>{photoDate(photo)}</span><small>{photo.format} · {photo.w}×{photo.h} · {humanSize(photo.size)}</small></span>
      </button>)}
    </div>
    <DialogContent className="photo-dialog" showCloseButton={false} finalFocus={() => trigger.current?.isConnected ? trigger.current : document.getElementById("main-content")} onKeyDown={event => {
      if ((event.key === "ArrowLeft" || event.key === "ArrowRight") && !(event.target instanceof HTMLElement && event.target.closest("input, textarea, [contenteditable=true]"))) { event.preventDefault(); event.stopPropagation(); step(event.key === "ArrowLeft" ? -1 : 1); }
    }}>
      <DialogHeader className="sr-only"><DialogTitle>{preview?.title || preview?.name || "照片"}</DialogTitle><DialogDescription>点击照片或关闭按钮返回；左右方向键切换照片。</DialogDescription></DialogHeader>
      <DialogClose render={<Button variant="overlay" size="icon" className="photo-close" id="lb-close" aria-label="返回照片" title="返回照片" />}><X aria-hidden="true" /></DialogClose>
      {preview && <><PhotoSharing key={`${preview.id}:${preview.version}`} photo={preview} enabled={!!selected} onStopped={() => {
        if (!sharedOnly) return;
        closePhoto();
        setPhotos(previous => previous.filter(photo => photo.id !== preview.id));
        total.current = Math.max(0, total.current - 1); onCount(total.current);
        setNotice("已停止分享。");
      }} /><div className="photo-stage" onTouchStart={event => { touch.current.x = event.changedTouches[0]?.clientX || 0; }} onTouchEnd={event => {
        const delta = (event.changedTouches[0]?.clientX || 0) - touch.current.x;
        if (Math.abs(delta) > 50) { touch.current.until = Date.now() + 400; step(delta > 0 ? -1 : 1); }
      }}>
        <Button variant="overlay" size="icon" className="photo-prev" id="lb-prev" disabled={selectedIndex === 0} aria-label="上一张" onClick={() => step(-1)}><ChevronLeft aria-hidden="true" /></Button>
        <OriginalPhoto key={preview.src} photo={preview} close={() => { if (Date.now() >= touch.current.until) closePhoto(); }} />
        <Button variant="overlay" size="icon" className="photo-next" id="lb-next" disabled={selectedIndex === photos.length - 1 && paging.current.done} aria-label="下一张" onClick={() => step(1)}><ChevronRight aria-hidden="true" /></Button>
        <p className="photo-caption">
          {selectedIndex >= 0 && <span>{selectedIndex + 1} / {total.current}</span>}
          {preview.title || preview.name}
        </p>
      </div>
      {infoOpen && <aside className="photo-info" id="lb-meta"><h2>照片信息</h2><dl>
        <div className="photo-album"><dt>所属相册</dt><dd><PhotoAlbumLink path={preview.name} /></dd></div>
        <div><dt>文件名</dt><dd>{preview.title || preview.name}</dd></div><div><dt>文件日期</dt><dd>{photoDate(preview)}</dd></div>
        <div><dt>格式</dt><dd>{preview.format}</dd></div><div><dt>文件大小</dt><dd>{humanSize(preview.size)}</dd></div>
        <div><dt>分辨率</dt><dd>{preview.w} × {preview.h}</dd></div><div><dt>像素</dt><dd>{(preview.w * preview.h).toLocaleString("zh-CN")}</dd></div>
      </dl></aside>}</>}
      <Button variant="overlay" size="icon" id="lb-meta-toggle" className="photo-info-toggle" aria-label={infoOpen ? "收起信息" : "显示信息"} title={infoOpen ? "收起信息" : "显示信息"} aria-expanded={infoOpen} aria-controls="lb-meta" onClick={() => setInfoOpen(value => !value)}><Info aria-hidden="true" /></Button>
    </DialogContent>
  </Dialog>;
}

function OriginalPhoto({ photo, close }: { photo: Photo; close: () => void }) {
  const [src, setSrc] = useState(photo.src);
  const [failed, setFailed] = useState(false);
  if (failed) {
    return <div className="photo-load-error" role="status">
      <p>原图暂时无法加载。</p>
      <Button variant="overlay" onClick={() => {
        const next = new URL(photo.src, location.origin);
        next.searchParams.set("retry", String(Date.now()));
        setSrc(next.pathname + next.search);
        setFailed(false);
      }}><RefreshCw data-icon="inline-start" aria-hidden="true" />重试</Button>
    </div>;
  }
  return <img id="lb-img" src={src} alt={photo.title || photo.name} referrerPolicy="no-referrer" onClick={close} onError={() => setFailed(true)} />;
}
