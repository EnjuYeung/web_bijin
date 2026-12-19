"use client";

import { useEffect, useMemo, useState, useSyncExternalStore } from "react";
import { ArrowDown, ArrowUp, Building2, Check, ChevronDown, ChevronUp, CircleAlert, Eraser, FolderHeart, LayoutGrid, List, Pencil, RefreshCw, Sparkles, Trash2, UserRound, UserRoundPen, Users, X, type LucideIcon } from "lucide-react";
import { PhotoThumbnail } from "@/components/photo-thumbnail";
import { api, type Album, type Person, type RecognizerView } from "@/lib/api";
import { createAlbumOrganizer, type Change, type Message, type Role, type RowState } from "@/lib/album-organizer";
import { organizeHTTP } from "@/lib/organize-http";
import { createRecognition, recognizeLimit, type Field as SuggestionField, type SuggestedName } from "@/lib/recognition";
import { recognitionHTTP } from "@/lib/recognition-http";
import { albumNames, directionLabel, emptyFilter, fillLabels, filtering, matchesFilter, nameCollator, readOrganizeSort, readOrganizeView, sortAlbums, sortFor, writeOrganizeSort, writeOrganizeView, type AlbumFilter, type AlbumSort, type AlbumSortKey, type FillState, type OrganizeView } from "@/lib/albums";
import { cleanName, nameIdentity, searchKey } from "@/lib/names";
import { OptionSelect } from "@/components/option-select";
import { PersonPicker } from "@/components/person-picker";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card, CardAction, CardContent, CardHeader, CardTitle } from "@/components/ui/card";
import { Checkbox } from "@/components/ui/checkbox";
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { Input } from "@/components/ui/input";
import { Alert, AlertDescription, AlertTitle } from "@/components/ui/alert";
import { Empty, EmptyDescription, EmptyHeader, EmptyMedia, EmptyTitle } from "@/components/ui/empty";
import { Skeleton } from "@/components/ui/skeleton";
import { Spinner } from "@/components/ui/spinner";

const fillChoices = (Object.keys(fillLabels) as FillState[]).map(value => ({ value, label: fillLabels[value] }));
const columnLabels: Partial<Record<AlbumSortKey, string>> = { name: "相册", author: "作者", model: "模特" };
// The root album's name says nothing about its people.
const recognizable = (album: Album) => album.id !== "." && (!album.author || !album.models.length);

// A count beside a card title: icon and number on screen, the whole phrase for
// hover and screen readers.
function Tally({ id, icon: Icon, before, value, after, alert, live }: { id?: string; icon: LucideIcon; before: string; value: string; after: string; alert?: boolean; live?: boolean }) {
  return <span id={id} className="card-count" data-alert={alert || undefined} title={before + value + after} aria-live={live ? "polite" : undefined}>
    <Icon aria-hidden="true" /><span className="sr-only">{before}</span>{value}<span className="sr-only">{after}</span>
  </span>;
}

function RowStatus({ state }: { state?: RowState }) {
  return <p className="organize-status" data-kind={state?.kind} role="status">
    {state?.kind === "saving" ? <><Spinner aria-hidden="true" />保存中</> : state?.kind === "saved" ? <><Check aria-hidden="true" />已保存</> : state?.kind === "uncertain" ? "待确认" : state?.kind === "waiting" ? "待保存（等待核对）" : state?.kind === "error" ? state.text : null}
  </p>;
}

// A recognition suggestion for one empty field, shown under its picker.
function SuggestionChip({ album, field, names, onAccept, onDismiss }: {
  album: Album; field: SuggestionField; names: SuggestedName[]; onAccept: () => void; onDismiss: () => void;
}) {
  const what = field === "author" ? "作者" : "模特";
  const text = names.map(name => name.name).join("、");
  return <div className="suggestion" role="group" aria-label={`「${album.name}」的${what}建议`}>
    <span className="suggestion-label">建议</span>
    <span className="suggestion-names">{names.map((name, index) => <span key={name.name} className="suggestion-name">{index > 0 && "、"}{name.name}{name.new && <Badge variant="outline" className="suggestion-new">新名字</Badge>}</span>)}</span>
    <span className="suggestion-actions">
      <Button variant="ghost" size="icon" aria-label={`接受${what}建议「${text}」`} title="接受" onClick={onAccept}><Check aria-hidden="true" /></Button>
      <Button variant="ghost" size="icon" aria-label={`忽略${what}建议「${text}」`} title="忽略" onClick={onDismiss}><X aria-hidden="true" /></Button>
    </span>
  </div>;
}

// What the confirmation says before recognizing the selected albums.
interface Asking { total: number; targets: string[]; skipped: number; root: boolean }

export default function OrganizePanel() {
  const [organizer] = useState(() => createAlbumOrganizer(organizeHTTP));
  const state = useSyncExternalStore(organizer.subscribe, organizer.getSnapshot, organizer.getSnapshot);
  const { albums, people, loadError, rows } = state;
  const [recognition] = useState(() => createRecognition(recognitionHTTP));
  const recognizing = useSyncExternalStore(recognition.subscribe, recognition.getSnapshot, recognition.getSnapshot);
  const [recognizer, setRecognizer] = useState<RecognizerView | null>(null);
  const [asking, setAsking] = useState<Asking | null>(null);
  const [view, setView] = useState<OrganizeView>(readOrganizeView);
  const [sort, setSort] = useState<AlbumSort>(readOrganizeSort);
  // Album order as last arranged; filling in a row does not move it.
  const [order, setOrder] = useState<string[] | null>(null);
  const [filter, setFilter] = useState("");
  const [fill, setFill] = useState<FillState>("all");
  const [peopleFilter, setPeopleFilter] = useState<AlbumFilter>(emptyFilter);
  // Albums that matched when a filter was set stay listed while being filled in.
  const [matching, setMatching] = useState<Set<string> | null>(null);
  const [peopleOpen, setPeopleOpen] = useState(false);
  const [selected, setSelected] = useState<string[]>([]);
  const [batchAuthor, setBatchAuthor] = useState<string[]>([]);
  const [batchModels, setBatchModels] = useState<string[]>([]);
  const [batchError, setBatchError] = useState<Message | null>(null);
  const batchMessage = batchError ?? state.batchMessage;
  function setBatchMessage(message: Message | null) { setBatchError(message); organizer.clearMessage("batch"); }
  const [editing, setEditing] = useState<{ role: Role; source: string; name: string } | null>(null);
  const [listError, setListError] = useState<Message | null>(null);
  const listMessage = listError ?? state.listMessage;
  function setListMessage(message: Message | null) { setListError(message); organizer.clearMessage("list"); }
  useEffect(() => {
    void organizer.load();
    const beforeLeave = (event: BeforeUnloadEvent) => {
      if (!organizer.getSnapshot().hasPending) return;
      event.preventDefault(); event.returnValue = "";
    };
    addEventListener("beforeunload", beforeLeave);
    return () => { removeEventListener("beforeunload", beforeLeave); organizer.stop(); };
  }, [organizer]);
  useEffect(() => {
    let alive = true;
    api<RecognizerView>("/api/recognizer").then(view => { if (alive) setRecognizer(view); }, () => { if (alive) setRecognizer(null); });
    return () => { alive = false; recognition.stop(); };
  }, [recognition]);
  useEffect(() => { if (albums && !order) setOrder(sortAlbums(albums, sort).map(album => album.id)); }, [albums, order, sort]);

  function arrange(next: AlbumSort = sort) {
    if (albums) setOrder(sortAlbums(albums, next).map(album => album.id));
  }
  function sortBy(key: AlbumSortKey) {
    const next: AlbumSort = sort.key === key ? { key, direction: sort.direction === "asc" ? "desc" : "asc" } : sortFor(key);
    setSort(next); writeOrganizeSort(next); arrange(next);
  }
  function changeView(next: OrganizeView) { setView(next); writeOrganizeView(next); }

  function saveRow(album: Album, change: Change) {
    organizer.submit({ kind: "assign", albums: [album.id], ...change });
  }

  function clearSelection() { setSelected([]); setBatchAuthor([]); setBatchModels([]); }
  function applyBatch() {
    const change: Change = {};
    if (batchAuthor.length) change.author = batchAuthor[0];
    if (batchModels.length) change.models = batchModels;
    if (!selected.length || (!change.author && !change.models)) { setBatchMessage({ text: "先选择作者或模特。", kind: "err" }); return; }
    setBatchError(null);
    organizer.submit({ kind: "assign", albums: selected, batch: true, ...change });
    clearSelection();
  }

  // Only empty fields get suggestions; a field filled meanwhile hides its own.
  function shown(album: Album) {
    const suggestion = recognizing.suggestions[album.id];
    return {
      author: !album.author && suggestion?.author ? suggestion.author : undefined,
      models: !album.models.length && suggestion?.models?.length ? suggestion.models : undefined,
    };
  }
  function accept(album: Album, field: SuggestionField) {
    const suggestion = shown(album);
    if (field === "author" && suggestion.author) saveRow(album, { author: suggestion.author.name });
    if (field === "models" && suggestion.models) saveRow(album, { models: suggestion.models.map(name => name.name) });
    recognition.drop(album.id, field);
  }
  // Albums with the same suggestion are saved together, like a batch edit.
  function acceptAll(list: Album[]) {
    const groups = new Map<string, { albums: string[]; change: Change }>();
    for (const album of list) {
      const suggestion = shown(album);
      const change: Change = {};
      if (suggestion.author) change.author = suggestion.author.name;
      if (suggestion.models) change.models = suggestion.models.map(name => name.name);
      if (!change.author && !change.models) continue;
      const key = JSON.stringify([change.author ?? null, change.models ?? null]);
      const group = groups.get(key) ?? { albums: [], change };
      group.albums.push(album.id);
      groups.set(key, group);
      if (change.author) recognition.drop(album.id, "author");
      if (change.models) recognition.drop(album.id, "models");
    }
    for (const { albums: ids, change } of groups.values()) organizer.submit({ kind: "assign", albums: ids, ...change });
  }

  function rename(person: Person, list: Person[], role: Role) {
    if (!editing) return;
    const name = cleanName(editing.name);
    if (!name) { setListMessage({ text: "名字不能为空。", kind: "err" }); return; }
    if (name === person.name) { setEditing(null); return; }
    const other = list.find(item => item.id !== person.id && nameIdentity(item.name) === nameIdentity(name));
    if (other && !confirm(`「${other.name}」已经在名单里。\n\n合并后，所有相册里的「${person.name}」都会改成「${name}」。继续？`)) return;
    setListError(null); setEditing(null);
    organizer.submit({ kind: "rename", role, personId: person.id, name });
  }
  function remove(person: Person, role: Role) {
    if (!confirm(`删除「${person.name}」？\n\n会从 ${person.albums} 本相册中去掉这个名字，照片不受影响。`)) return;
    setListError(null);
    organizer.submit({ kind: "remove", role, personId: person.id });
  }
  function cleanStale(count: number) {
    if (!confirm(`清理 ${count} 本已不存在的相册的作者和模特记录？\n\n名单里的名字会保留。`)) return;
    setListError(null);
    organizer.submit({ kind: "cleanStale" });
  }

  const visible = useMemo(() => {
    const wanted = searchKey(filter);
    const listed = (albums ?? []).filter(album => (!wanted || searchKey(album.name).includes(wanted) || searchKey(album.id).includes(wanted)) && (!matching || matching.has(album.id)));
    // Albums new since the last arrange go after the arranged ones.
    const rank = new Map((order ?? []).map((id, index) => [id, index]));
    return sortAlbums(listed, sort).sort((a, b) => (rank.get(a.id) ?? rank.size) - (rank.get(b.id) ?? rank.size));
  }, [albums, filter, matching, order, sort]);
  const names = useMemo(() => albumNames(albums ?? []), [albums]);
  const visibleIds = visible.map(album => album.id);
  const withSuggestions = visible.filter(album => { const suggestion = shown(album); return suggestion.author || suggestion.models; });
  const allSelected = visibleIds.length > 0 && visibleIds.every(id => selected.includes(id));
  const someSelected = !allSelected && visibleIds.some(id => selected.includes(id));
  function toggle(id: string, on: boolean) {
    setBatchMessage(null);
    setSelected(previous => on ? [...previous.filter(item => item !== id), id] : previous.filter(item => item !== id));
  }
  function toggleAll() {
    setBatchMessage(null);
    setSelected(previous => allSelected ? previous.filter(id => !visibleIds.includes(id)) : [...new Set([...previous, ...visibleIds])]);
  }
  // Any filter change drops the selection, so what is selected is always on screen.
  function filtered() { clearSelection(); setBatchMessage(null); arrange(); }
  function applyFilter(nextFill: FillState, nextFilter: AlbumFilter) {
    setFill(nextFill); setPeopleFilter(nextFilter); filtered();
    setMatching(filtering(nextFilter, nextFill) && albums ? new Set(albums.filter(album => matchesFilter(album, nextFilter, nextFill)).map(album => album.id)) : null);
  }
  function clearFilters() { setFilter(""); applyFilter("all", emptyFilter); }

  // Recognition: a selected album's button covers the whole selection after a
  // confirmation; any other album's button covers only that album.
  const canRecognize = !!recognizer?.configured;
  const waiting = new Set(recognizing.waiting);
  function recognizeFrom(album: Album) {
    if (selected.length < 2 || !selected.includes(album.id)) { void recognition.run([album.id]); return; }
    const chosen = visible.filter(item => selected.includes(item.id));
    const targets = chosen.filter(recognizable).map(item => item.id);
    setAsking({ total: chosen.length, targets, skipped: chosen.length - targets.length, root: chosen.some(item => item.id === ".") });
  }
  function startAsked() {
    if (asking) void recognition.run(asking.targets);
    setAsking(null);
  }
  function recognizeButton(album: Album) {
    const many = selected.length > 1 && selected.includes(album.id);
    const reason = album.id === "." ? "根目录相册不识别" : recognizable(album) ? "" : "作者和模特都已填写";
    const title = reason || (many ? `识别所选的 ${selected.length} 本相册` : "识别这本相册");
    return <Button variant="ghost" size="icon" className="organize-ai-button" disabled={!!reason || recognizing.running} focusableWhenDisabled
      aria-label={reason ? `「${album.name}」${reason}` : many ? title : `识别「${album.name}」`} title={title} onClick={() => recognizeFrom(album)}>
      {waiting.has(album.id) ? <Spinner aria-hidden="true" /> : <Sparkles aria-hidden="true" />}
    </Button>;
  }
  const status = recognizer && !recognizer.configured ? <>还没有配置识别服务，<a href="/?view=settings&tab=recognizer">去设置页配置</a>。</>
    : recognizing.running ? `识别中 ${recognizing.done} / ${recognizing.total}` : recognizing.summary;
  const acceptable = withSuggestions.length > 0 && !recognizing.running;
  const hint = !!status || recognizing.failures.length > 0 || acceptable;

  function sortButton(key: AlbumSortKey) {
    const active = sort.key === key;
    const flipped: AlbumSort = { key, direction: sort.direction === "asc" ? "desc" : "asc" };
    const label = active ? `按${columnLabels[key]}排序：${directionLabel(sort)}，点击改为${directionLabel(flipped)}` : `按${columnLabels[key]}排序`;
    return <Button id={"organize-sort-" + key} variant="ghost" className="organize-sort" aria-pressed={active} aria-label={label} title={label} onClick={() => sortBy(key)}>
      {columnLabels[key]}{active && (sort.direction === "asc" ? <ArrowUp data-icon="inline-end" aria-hidden="true" /> : <ArrowDown data-icon="inline-end" aria-hidden="true" />)}
    </Button>;
  }

  function nameList(title: string, role: "author" | "model", list: Person[]) {
    return <section className="people-list" aria-labelledby={"people-" + role}>
      <h3 id={"people-" + role}>{title}<span>{list.length}</span></h3>
      {!list.length ? <p className="people-none">还没有{title}，在上面给相册填写后会出现在这里。</p> : <ul>
        {[...list].sort((a, b) => nameCollator.compare(a.name, b.name)).map(person => <li key={person.id}>
          {editing?.role === role && editing.source === person.name ? <form className="people-rename" onSubmit={event => { event.preventDefault(); rename(person, list, role); }}>
            <Input aria-label={`「${person.name}」的新名字`} value={editing.name} maxLength={40} autoFocus
              onChange={event => setEditing({ role, source: person.name, name: event.target.value })}
              onKeyDown={event => { if (event.key === "Escape") { event.preventDefault(); setEditing(null); } }} />
            <Button type="submit" size="icon" aria-label="保存新名字" title="保存"><Check aria-hidden="true" /></Button>
            <Button type="button" variant="ghost" size="icon" aria-label="取消改名" title="取消" onClick={() => setEditing(null)}><X aria-hidden="true" /></Button>
          </form> : <>
            <span className="people-name">{person.name}</span>
            <small>{person.albums} 本</small>
            <Button variant="ghost" size="icon" aria-label={`改名「${person.name}」`} title="改名" onClick={() => { setEditing({ role, source: person.name, name: person.name }); setListMessage(null); }}><Pencil aria-hidden="true" /></Button>
            <Button variant="ghost" size="icon" aria-label={`删除「${person.name}」`} title="删除" onClick={() => remove(person, role)}><Trash2 aria-hidden="true" /></Button>
          </>}
        </li>)}
      </ul>}
    </section>;
  }

  if (!albums && !loadError) return <div className="organize-shell" role="status" aria-label="正在读取相册"><Skeleton className="h-64" /><Skeleton className="h-48" /></div>;
  return <div id="organize" className="organize-shell">
    {loadError && <Alert variant="destructive"><CircleAlert aria-hidden="true" /><AlertTitle>相册暂时读不出来</AlertTitle><AlertDescription>{loadError}<Button variant="outline" onClick={() => void organizer.load()}><RefreshCw data-icon="inline-start" aria-hidden="true" />重试</Button></AlertDescription></Alert>}
    {state.uncertain && <Alert id="organize-confirmation"><CircleAlert aria-hidden="true" /><AlertTitle>保存结果待确认</AlertTitle><AlertDescription>
      <p>{state.uncertain.text}</p><p>可以继续填写；后续修改会等这次结果查清后再保存。</p>
      <div className="form-actions"><Button id="organize-verify" variant="outline" disabled={state.uncertain.checking} onClick={() => void organizer.verify()}><RefreshCw data-icon="inline-start" aria-hidden="true" />{state.uncertain.checking ? "正在核对…" : "再次核对"}</Button>
      {state.uncertain.canRetry && <Button id="organize-retry" onClick={() => organizer.retry()}>重试这次保存</Button>}</div>
    </AlertDescription></Alert>}
    {state.rejection && <Alert variant="destructive" id="organize-rejection"><CircleAlert aria-hidden="true" /><AlertTitle>有一项修改未保存</AlertTitle><AlertDescription>{state.rejection}。该项已恢复，后续填写仍保留。</AlertDescription></Alert>}
    {albums && people && <>
      {/* Visible overflow lets the column titles and the batch bar stick to the screen. */}
      <Card className="source-card overflow-visible">
        <CardHeader>
          <CardTitle className="card-title-row"><h2><UserRoundPen aria-hidden="true" />整理相册</h2>
            {albums.length > 0 && <span className="card-counts"><Tally id="organize-count" icon={FolderHeart} live before={visible.length === albums.length ? "共 " : "显示 "} value={visible.length === albums.length ? albums.length.toLocaleString("zh-CN") : `${visible.length.toLocaleString("zh-CN")} / ${albums.length.toLocaleString("zh-CN")}`} after=" 本相册" /></span>}
          </CardTitle>
          {albums.length > 0 && <CardAction><div className="organize-views" role="group" aria-label="显示方式">
            <Button id="organize-view-list" variant="ghost" size="icon" aria-pressed={view === "list"} aria-label="列表视图" title="列表视图" onClick={() => changeView("list")}><List aria-hidden="true" /></Button>
            <Button id="organize-view-grid" variant="ghost" size="icon" aria-pressed={view === "grid"} aria-label="网格视图" title="网格视图" onClick={() => changeView("grid")}><LayoutGrid aria-hidden="true" /></Button>
          </div></CardAction>}
        </CardHeader>
        <CardContent className="organize-content" data-view={view} data-recognize={canRecognize || undefined}>
          {!albums.length ? <Empty><EmptyHeader><EmptyMedia variant="icon"><UserRoundPen aria-hidden="true" /></EmptyMedia><EmptyTitle>还没有相册</EmptyTitle><EmptyDescription>照片进入相册后，就可以在这里填写作者和模特。</EmptyDescription></EmptyHeader></Empty> : <>
            <div className="organize-filters">
              <Input id="organize-filter" className="organize-filter" type="search" aria-label="按相册名筛选" placeholder="按相册名筛选" value={filter} onChange={event => { setFilter(event.target.value); filtered(); }} />
              <OptionSelect id="organize-fill" label="按填写情况筛选" value={fill} choices={fillChoices} onChange={value => applyFilter(value, peopleFilter)} />
              <PersonPicker label="按作者筛选" placeholder="全部作者" multiple create={false} people={names.authors} value={peopleFilter.authors} onChange={authors => applyFilter(fill, { ...peopleFilter, authors })} />
              <PersonPicker label="按模特筛选" placeholder="全部模特" multiple create={false} people={names.models} value={peopleFilter.models} onChange={models => applyFilter(fill, { ...peopleFilter, models })} />
              {(filter || matching) && <Button id="organize-clear" variant="ghost" onClick={clearFilters}><X data-icon="inline-start" aria-hidden="true" />清除筛选</Button>}
            </div>
            <div id="organize-recognize" className="organize-recognize" hidden={!hint}>
              <p id="recognize-status" className="form-message" data-kind={recognizing.running ? "wait" : recognizing.failures.length ? "err" : recognizing.summary ? "ok" : undefined} role="status" aria-live="polite">{status}</p>
              {acceptable && <Button id="recognize-accept-all" onClick={() => acceptAll(withSuggestions)}><Check data-icon="inline-start" aria-hidden="true" />接受全部建议（{withSuggestions.length} 本）</Button>}
              {recognizing.failures.length > 0 && <ul id="recognize-failures" className="recognize-failures">{recognizing.failures.map(text => <li key={text}>{text}</li>)}</ul>}
            </div>
            <div id="organize-head" className="organize-head" role="group" aria-label="全选与排序">
              <span className="organize-check"><Checkbox id="organize-select-all" aria-label="全选当前列表" checked={allSelected} indeterminate={someSelected} disabled={!visible.length} onCheckedChange={toggleAll} /></span>
              <span className="organize-sorts"><span className="organize-sort-label" aria-hidden="true">排序</span>{sortButton("name")}{sortButton("author")}{sortButton("model")}</span>
              {canRecognize && <span className="organize-head-ai" role="img" aria-label="识别建议" title="识别建议"><Sparkles aria-hidden="true" /></span>}
            </div>
            <ul id="organize-list" className="organize-list" aria-label="相册的作者与模特">
              {visible.map(album => <li key={album.id} className="organize-row">
                <span className="organize-check"><Checkbox checked={selected.includes(album.id)} onCheckedChange={checked => toggle(album.id, checked)} aria-label={`选择「${album.name}」`} /></span>
                <span className="organize-cover"><PhotoThumbnail key={album.cover.thumb} photo={album.cover} lazy /></span>
                <div className="organize-album"><strong title={album.id === "." ? album.name : album.id}>{album.name}</strong><small>{album.count.toLocaleString("zh-CN")} 张 · {album.addedDate}{album.id.includes("/") ? " · " + album.id : ""}</small><RowStatus state={rows[album.id]} /></div>
                <div className="organize-author"><PersonPicker label={`「${album.name}」的作者`} placeholder="作者" people={people.authors} value={album.author ? [album.author.name] : []} onChange={names => saveRow(album, { author: names[0] ?? "" })} />
                  {shown(album).author && <SuggestionChip album={album} field="author" names={[shown(album).author!]} onAccept={() => accept(album, "author")} onDismiss={() => recognition.drop(album.id, "author")} />}</div>
                <div className="organize-models"><PersonPicker label={`「${album.name}」的模特`} placeholder="模特" multiple people={people.models} value={album.models.map(model => model.name)} onChange={names => saveRow(album, { models: names })} />
                  {shown(album).models && <SuggestionChip album={album} field="models" names={shown(album).models!} onAccept={() => accept(album, "models")} onDismiss={() => recognition.drop(album.id, "models")} />}</div>
                {canRecognize && <span className="organize-ai">{recognizeButton(album)}</span>}
              </li>)}
            </ul>
            {!visible.length && <p className="note">没有符合条件的相册。</p>}
            {(selected.length > 0 || batchMessage) && <div id="organize-batch" className="organize-batch" role="group" aria-label="批量设置所选相册">
              {selected.length > 0 && <>
                <div className="organize-batch-fields">
                  <PersonPicker id="batch-author" label="批量设置作者" placeholder="作者" people={people.authors} value={batchAuthor} onChange={setBatchAuthor} />
                  <PersonPicker id="batch-models" label="批量设置模特" placeholder="模特（可多位）" multiple people={people.models} value={batchModels} onChange={setBatchModels} />
                </div>
                <div className="organize-batch-actions">
                  <strong id="organize-selected" className="organize-batch-count">已选 {selected.length} 本</strong>
                  <Button id="organize-apply" title="留空的一项保持不变" onClick={applyBatch}>应用到所选相册</Button>
                  <Button id="organize-unselect" variant="ghost" aria-label="取消选择" title="取消选择" onClick={() => { clearSelection(); setBatchMessage(null); }}><X data-icon="inline-start" aria-hidden="true" /><span className="organize-unselect-text">取消选择</span></Button>
                </div>
              </>}
              {batchMessage && <p id="organize-batch-message" className="form-message" data-kind={batchMessage.kind} role="status">{batchMessage.text}</p>}
              {!selected.length && <Button id="organize-batch-close" variant="ghost" size="icon" aria-label="关闭提示" title="关闭" onClick={() => setBatchMessage(null)}><X aria-hidden="true" /></Button>}
            </div>}
          </>}
        </CardContent>
      </Card>
      <Dialog open={!!asking} onOpenChange={open => { if (!open) setAsking(null); }}>
        <DialogContent id="recognize-confirm">
          {asking && <><DialogHeader><DialogTitle>识别所选的 {asking.total} 本相册？</DialogTitle>
            <DialogDescription>{asking.skipped ? `其中 ${asking.targets.length} 本有空着的作者或模特，会发给识别服务；${asking.skipped} 本${asking.root ? "已填满或是根目录" : "已填满"}，跳过。` : `这 ${asking.total} 本都有空着的作者或模特，会发给识别服务。`}{asking.targets.length > recognizeLimit && `每次最多 ${recognizeLimit} 本，按当前顺序识别前 ${recognizeLimit} 本。`}</DialogDescription></DialogHeader>
            <DialogFooter><Button variant="outline" onClick={() => setAsking(null)}>取消</Button><Button id="recognize-confirm-start" onClick={startAsked}><Sparkles data-icon="inline-start" aria-hidden="true" />开始识别</Button></DialogFooter></>}
        </DialogContent>
      </Dialog>
      <Card className="source-card" id="people-card">
        <CardHeader>
          <CardTitle className="card-title-row"><h2><Users aria-hidden="true" />作者与模特名单</h2>
            <span className="card-counts">
              <Tally id="people-authors-count" icon={Building2} before="作者 " value={people.authors.length.toLocaleString("zh-CN")} after=" 位" />
              <Tally id="people-models-count" icon={UserRound} before="模特 " value={people.models.length.toLocaleString("zh-CN")} after=" 位" />
              {people.stale > 0 && <Tally id="people-stale-count" icon={CircleAlert} alert before="" value={people.stale.toLocaleString("zh-CN")} after=" 本相册的记录已失效" />}
            </span>
          </CardTitle>
          <CardAction><Button id="people-toggle" variant="outline" aria-expanded={peopleOpen} aria-controls="people-content" onClick={() => setPeopleOpen(open => !open)}>{peopleOpen ? <ChevronUp data-icon="inline-start" aria-hidden="true" /> : <ChevronDown data-icon="inline-start" aria-hidden="true" />}{peopleOpen ? "收起名单" : "展开名单"}</Button></CardAction>
        </CardHeader>
        {peopleOpen && <CardContent id="people-content" className="organize-content">
          {people.stale > 0 && <Alert id="organize-stale"><CircleAlert aria-hidden="true" /><AlertTitle>有 {people.stale} 本相册的文件夹已经不存在</AlertTitle><AlertDescription>文件夹可能被改名或删除了，它们的作者和模特记录还在，改回原名会自动恢复。确定不再需要时可以清理。<Button variant="outline" onClick={() => void cleanStale(people.stale)}><Eraser data-icon="inline-start" aria-hidden="true" />清理失效记录</Button></AlertDescription></Alert>}
          <div className="people-columns">{nameList("作者", "author", people.authors)}{nameList("模特", "model", people.models)}</div>
          {listMessage && <p id="people-message" className="form-message" data-kind={listMessage.kind} role="status">{listMessage.text}</p>}
        </CardContent>}
      </Card>
    </>}
  </div>;
}
