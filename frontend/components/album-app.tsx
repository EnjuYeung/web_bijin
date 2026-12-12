"use client";

import { lazy, Suspense, useCallback, useEffect, useRef, useState } from "react";
import { ArrowLeft, Contrast, Folder, Images, Menu, PanelLeftClose, Terminal, X, Link2, LogOut, Moon, Settings2, Sun, Upload, ListFilter } from "lucide-react";
import { Button } from "@/components/ui/button";
import { Spinner } from "@/components/ui/spinner";
import { GallerySkeleton } from "@/components/gallery-skeleton";
import { signedOutKey, signedOutSince } from "@/lib/api";
import { modeLabels, usePreferences } from "@/lib/preferences";
import { PhotoGallery } from "@/components/photo-gallery";
import { Albums } from "@/components/albums";

const UploadPanel = lazy(() => import("@/components/upload-panel"));
const SettingsPanel = lazy(() => import("@/components/settings-panel"));
const OrganizePanel = lazy(() => import("@/components/organize-panel"));
type View = "photos" | "albums" | "album" | "settings" | "upload" | "organize";
const titles: Record<Exclude<View, "album">, string> = { photos: "照片", albums: "相册", settings: "设置", upload: "上传", organize: "整理" };

export function AlbumApp() {
  const [view, setView] = useState<View>("photos");
  const [album, setAlbum] = useState<string | null>(null);
  const [title, setTitle] = useState("照片");
  const [count, setCount] = useState<number | null>(null);
  const [ready, setReady] = useState(false);
  const [timezone, setTimezone] = useState("Asia/Shanghai");
  const [leaving, setLeaving] = useState(false);
  // Sharing controls stay out of the way until asked for, once per visit. The
  // photos page is a plain gallery and has none.
  const [sharing, setSharing] = useState(false);
  const { expanded, mobile, mode, toggleSidebar, cycleMode } = usePreferences(timezone);
  const drawer = useRef<HTMLDialogElement>(null);
  const updateCount = useCallback((value: number) => setCount(value), []);
  const updateTitle = useCallback((value: string) => setTitle(value), []);

  useEffect(() => {
    const query = new URLSearchParams(location.search);
    const folder = query.get("album");
    const page = query.get("view");
    const next: View = query.has("album") ? "album" : page === "albums" || page === "settings" || page === "upload" || page === "organize" ? page : "photos";
    setAlbum(folder);
    setView(next);
    setSharing(next === "album" && query.get("shared") === "1");
    setTitle(next === "album" ? folder === "." ? "根目录" : folder?.split("/").pop() || "相册" : titles[next]);
    setReady(true);
    const controller = new AbortController();
    fetch("/api/health", { signal: controller.signal }).then(r => r.json()).then(data => {
      if (data.tz) setTimezone(data.tz);
    }).catch(() => {});
    return () => controller.abort();
  }, []);
  useEffect(() => {
    // Logging out in another tab, or before Back brought this page back from
    // the browser's memory, sends this page to the login page too.
    const loadedAt = Date.now();
    const leave = () => location.replace("/login?out=1");
    const onStorage = (event: StorageEvent) => { if (event.key === signedOutKey && signedOutSince(loadedAt)) leave(); };
    const onShow = (event: PageTransitionEvent) => {
      if (!event.persisted) return;
      if (signedOutSince(loadedAt)) leave();
      else setLeaving(false); // the logout never got through, e.g. offline
    };
    addEventListener("storage", onStorage);
    addEventListener("pageshow", onShow);
    return () => { removeEventListener("storage", onStorage); removeEventListener("pageshow", onShow); };
  }, []);
  function logout() {
    // An upload in progress makes the browser ask before leaving. If it does,
    // the person may choose to stay, so the button must not stay "正在退出…".
    const ask = new Event("beforeunload", { cancelable: true });
    dispatchEvent(ask);
    if (!ask.defaultPrevented) setLeaving(true);
  }
  useEffect(() => {
    const dialog = drawer.current;
    if (!dialog) return;
    if (expanded && !dialog.open) dialog.showModal();
    if (!expanded && dialog.open) dialog.close();
  }, [expanded, mobile]);
  useEffect(() => {
    const resetDrawer = (event: PageTransitionEvent) => {
      if (event.persisted && mobile) toggleSidebar(false);
    };
    addEventListener("pageshow", resetDrawer);
    return () => removeEventListener("pageshow", resetDrawer);
  }, [mobile, toggleSidebar]);
  const albumsActive = view === "albums" || view === "album";
  const ThemeIcon = mode === "night" ? Moon : mode === "day" ? Sun : Contrast;

  const navigation = <aside id="sidebar" className="sidebar" aria-label="图库导航">
    <div className="sidebar-head">
      <Button variant="brand" id="sidebar-brand" className="brand" aria-expanded={expanded} aria-controls="sidebar-nav"
        aria-label={`Juen's，${expanded ? "收起" : "展开"}导航`} title={expanded ? "收起导航" : "展开导航"} onClick={() => toggleSidebar()}>
        <Terminal aria-hidden="true" className="brand-mark" />
        <span className="brand-full">Juen&apos;s</span>
        {mobile ? <X className="brand-action" aria-hidden="true" /> : <PanelLeftClose className="brand-action" aria-hidden="true" />}
      </Button>
    </div>
    <nav id="sidebar-nav" className="sidebar-nav">
      <a id="nav-photos" className="nav-item" href="/" title="照片" aria-label="照片" aria-current={view === "photos" ? "page" : undefined}><Images aria-hidden="true" /><span>照片</span></a>
      <a id="nav-albums" className="nav-item" href="/?view=albums" title="相册" aria-label="相册" aria-current={albumsActive ? "page" : undefined}><Folder aria-hidden="true" /><span>相册</span></a>
      <a id="nav-organize" className="nav-item" href="/?view=organize" title="整理" aria-label="整理" aria-current={view === "organize" ? "page" : undefined}><ListFilter aria-hidden="true" /><span>整理</span></a>
      <a id="nav-upload" className="nav-item" href="/?view=upload" title="上传" aria-label="上传" aria-current={view === "upload" ? "page" : undefined}><Upload aria-hidden="true" /><span>上传</span></a>
      <a id="nav-settings" className="nav-item" href="/?view=settings" title="设置" aria-label="设置" aria-current={view === "settings" ? "page" : undefined}><Settings2 aria-hidden="true" /><span>设置</span></a>
    </nav>
    <form className="sidebar-logout" method="post" action="/logout" onSubmit={logout}>
      <button id="nav-logout" className="nav-item" type="submit" disabled={leaving} title="退出登录" aria-label={leaving ? "正在退出登录" : "退出登录"}>
        {leaving ? <Spinner aria-hidden="true" /> : <LogOut aria-hidden="true" />}<span>{leaving ? "正在退出…" : "退出登录"}</span>
      </button>
    </form>
  </aside>;

  return <>
    <title>{title + " · Juen's"}</title>
    <a className="skip-link" href="#main-content">跳到主要内容</a>
    {mobile ? <dialog ref={drawer} id="nav-drawer" aria-label="图库导航"
      onClose={event => { if (!event.currentTarget.open) toggleSidebar(false); }}
      onClick={event => { if (event.target === event.currentTarget) drawer.current?.close(); }}>
      {navigation}
    </dialog> : navigation}
    <div className="app-main">
      <header className="top">
        <div className="page-heading">
          {mobile && <Button id="nav-menu" variant="ghost" size="icon" aria-label="展开导航" aria-controls="nav-drawer"
            aria-expanded={expanded} onClick={() => toggleSidebar(true)}><Menu aria-hidden="true" /></Button>}
          {view === "album" && <Button id="album-back" variant="ghost" size="icon" render={<a href="/?view=albums" />} nativeButton={false} aria-label="返回相册" title="返回相册"><ArrowLeft aria-hidden="true" /></Button>}
          <span className="path-root" aria-hidden="true">~/</span>
          <h1 id="page-title" title={title}>{title}</h1>
          {view !== "settings" && view !== "upload" && view !== "organize" && <p id="count" aria-live="polite" aria-atomic="true" aria-label={count === null ? "正在读取数量" : `${count} ${view === "albums" ? "个相册" : "张照片"}`}>{count === null ? "—" : count.toLocaleString("zh-CN")}</p>}
        </div>
        <div className="top-actions">
          {albumsActive && <Button id="share-toggle" variant="ghost" size="icon" aria-pressed={sharing} aria-label="管理分享" title={sharing ? "管理分享：已打开；点击收起" : "管理分享：点击打开"} onClick={() => setSharing(on => !on)}><Link2 aria-hidden="true" /></Button>}
          <Button id="theme-btn" variant="ghost" size="icon" aria-label={`显示模式：${modeLabels[mode]}；点击切换`} title={`显示模式：${modeLabels[mode]}；点击切换`} onClick={cycleMode}><ThemeIcon aria-hidden="true" /><span>{modeLabels[mode]}</span></Button>
        </div>
      </header>
      <main id="main-content" tabIndex={-1}>
        {!ready ? <GallerySkeleton /> : view === "upload" ? <Suspense fallback={<GallerySkeleton />}><UploadPanel /></Suspense> : view === "organize" ? <Suspense fallback={<GallerySkeleton />}><OrganizePanel /></Suspense> : view === "settings" ? <Suspense fallback={<GallerySkeleton />}><SettingsPanel /></Suspense> : view === "albums" ? <Albums sharing={sharing} onCount={updateCount} /> : <PhotoGallery key={album ?? "all"} album={album} sharing={sharing} onCount={updateCount} onTitle={updateTitle} />}
      </main>
    </div>
  </>;
}
