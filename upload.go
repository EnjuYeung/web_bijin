package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"path"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/minio/minio-go/v7"
)

const uploadMaxBytes int64 = 50_000_000
const uploadTaskTTL = time.Hour

type uploadInput struct {
	Target string `json:"target"`
	Path   string `json:"path"`
	Size   int64  `json:"size"`
}

type uploadTask struct {
	ID                string `json:"id"`
	Target            string `json:"target"`
	Path              string `json:"path"`
	Phase             string `json:"phase"`
	Message           string `json:"message,omitempty"`
	Saved             bool   `json:"saved"`
	Retryable         bool   `json:"retryable"`
	TransferRetryable bool   `json:"transferRetryable"`
	Code              string `json:"code,omitempty"`
	size              int64
	kind              string
	key               string
	src               *s3PhotoSource
	created           time.Time
}

type uploadAPI struct {
	store   *store
	scanner *scanner
	sources *sourceSet
	mu      sync.Mutex
	tasks   map[string]*uploadTask
	sweepAt time.Time
}

func newUploadAPI(st *store, sc *scanner, sources *sourceSet) *uploadAPI {
	return &uploadAPI{store: st, scanner: sc, sources: sources, tasks: make(map[string]*uploadTask)}
}

const uploadOriginError = "只能从相册网站上传"

// Writes use the existing session and same-origin browser requests, and never
// take a filesystem root or S3 credentials from the client.
func (a *uploadAPI) routes(mux *http.ServeMux, gate *authGate) {
	mux.Handle("GET /api/upload-targets", gate.protect(http.HandlerFunc(a.targets)))
	mux.Handle("POST /api/uploads", gate.protectWrite(uploadOriginError, true, a.prepare))
	mux.Handle("GET /api/uploads/{id}", gate.protect(http.HandlerFunc(a.status)))
	mux.Handle("PUT /api/uploads/{id}/local", gate.protectWrite(uploadOriginError, false, rejectLocalUpload))
	mux.Handle("POST /api/uploads/{id}/complete", gate.protectWrite(uploadOriginError, true, a.complete))
	mux.Handle("POST /api/uploads/{id}/verify", gate.protectWrite(uploadOriginError, true, a.verify))
	mux.Handle("POST /api/uploads/{id}/retry", gate.protectWrite(uploadOriginError, true, a.retry))
}

func (a *uploadAPI) targets(w http.ResponseWriter, r *http.Request) {
	targets := make([]map[string]string, 0)
	for _, src := range a.sources.all() {
		if _, ok := src.Src.(*s3PhotoSource); ok {
			targets = append(targets, map[string]string{"id": src.ID, "name": src.Name, "kind": "s3"})
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"targets": targets, "maxBytes": uploadMaxBytes, "maxFiles": 10000})
}

func uploadPath(in uploadInput) (string, string, error) {
	valid := func(v string) bool {
		if v == "" || !utf8.ValidString(v) || strings.ContainsAny(v, "\\\x00") || path.IsAbs(v) || path.Clean(v) != v {
			return false
		}
		for _, part := range strings.Split(v, "/") {
			if strings.HasPrefix(part, ".") || strings.ContainsAny(part, "\r\n") {
				return false
			}
		}
		return true
	}
	if !valid(in.Path) || len(strings.Split(in.Path, "/")) > 2 {
		return "", "", invalid("只允许图片或所选文件夹的直属图片，不能上传子文件夹")
	}
	kind := map[string]string{".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".png": "image/png", ".webp": "image/webp", ".gif": "image/gif"}[strings.ToLower(path.Ext(in.Path))]
	if kind == "" {
		return "", "", invalid("只支持 JPG、JPEG、PNG、WebP 和 GIF 图片")
	}
	if in.Size < 1 || in.Size > uploadMaxBytes {
		return "", "", invalid("每张图片必须大于 0 字节且不超过 50 MB")
	}
	if len(in.Path) > 1024 {
		return "", "", invalid("图片路径过长")
	}
	return in.Path, kind, nil
}

// Check existing parents before opening a destination; os.Root still enforces
// the boundary if directory entries change after this check.
func rejectLocalUpload(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusBadRequest, map[string]string{"error": "本地图库上传已停用，请选择对象存储"})
}

func (a *uploadAPI) prepare(w http.ResponseWriter, r *http.Request) {
	var in uploadInput
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "上传信息格式不正确"})
		return
	}
	rel, kind, err := uploadPath(in)
	if err != nil {
		writeStorageError(w, err)
		return
	}
	t := &uploadTask{Target: in.Target, Path: rel, Phase: "waiting", Retryable: true, TransferRetryable: true, size: in.Size, kind: kind, created: time.Now()}
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		writeStorageError(w, err)
		return
	}
	t.ID = hex.EncodeToString(random[:])
	if in.Target == localSourceID {
		rejectLocalUpload(w, r)
		return
	}
	t.key = sourceKeyRoot + in.Target + "/" + rel
	t.src, _, err = a.sources.originalSource(t.key)
	if err != nil || keyOwner(t.key) != in.Target {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "所选对象存储不存在或不可用"})
		return
	}
	if _, err := t.src.Stat(r.Context(), rel); err == nil {
		t.Phase, t.Message = "skipped", "已存在同名文件，已跳过"
	} else if !isNotFound(err) {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": describeSourceError(err)})
		return
	}

	a.mu.Lock()
	if time.Now().After(a.sweepAt) {
		for id, old := range a.tasks {
			if old.Phase != "processing" && time.Since(old.created) > uploadTaskTTL {
				delete(a.tasks, id)
			}
		}
		a.sweepAt = time.Now().Add(time.Minute)
	}
	if len(a.tasks) >= 10000 {
		for id, old := range a.tasks {
			if old.Phase == "done" || old.Phase == "skipped" {
				delete(a.tasks, id)
				break
			}
		}
	}
	if len(a.tasks) >= 10000 {
		a.mu.Unlock()
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "上传任务过多，请等当前批次完成"})
		return
	}
	a.tasks[t.ID] = t
	a.mu.Unlock()
	if t.Phase == "skipped" {
		a.reply(w, t)
		return
	}
	headers := http.Header{"Content-Type": {kind}}
	// Resolve the region using the existing reader. Signing uses the public
	// address and the very same configured access/secret key.
	client, err := t.src.publicClient(r.Context())
	if err != nil {
		a.fail(t, describeSourceError(err), false)
		a.reply(w, t)
		return
	}
	key, err := t.src.objectKey(rel)
	if err != nil || len(key) > 1024 {
		a.fail(t, "对象路径不正确或过长", false)
		a.reply(w, t)
		return
	}
	headers.Set("If-None-Match", "*")
	headers.Set("X-Amz-Meta-Bijin-Upload", t.ID)
	signedHeaders := headers.Clone()
	signedHeaders.Set("Content-Length", fmt.Sprint(t.size))
	u, err := client.PresignHeader(r.Context(), http.MethodPut, t.src.cfg.Bucket, key, 15*time.Minute, nil, signedHeaders)
	if err != nil {
		a.fail(t, describeSourceError(err), false)
		a.reply(w, t)
		return
	}
	flat := map[string]string{}
	for key := range headers {
		flat[key] = headers.Get(key)
	}
	writeJSON(w, http.StatusCreated, map[string]any{"task": a.snapshot(t), "url": u.String(), "method": "PUT", "headers": flat})
}

func (a *uploadAPI) find(w http.ResponseWriter, r *http.Request) *uploadTask {
	a.mu.Lock()
	t := a.tasks[r.PathValue("id")]
	a.mu.Unlock()
	if t == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "上传任务已过期，请重新添加图片"})
	}
	return t
}

func (a *uploadAPI) snapshot(t *uploadTask) uploadTask {
	a.mu.Lock()
	defer a.mu.Unlock()
	return *t
}

func (a *uploadAPI) reply(w http.ResponseWriter, t *uploadTask) {
	writeJSON(w, http.StatusOK, map[string]any{"task": a.snapshot(t)})
}

func (a *uploadAPI) fail(t *uploadTask, message string, retryable bool) {
	a.mu.Lock()
	t.Phase, t.Message, t.Retryable = "error", message, retryable
	a.mu.Unlock()
}

func (a *uploadAPI) failTransfer(t *uploadTask, message string, retryable bool) {
	a.mu.Lock()
	t.Phase, t.Message, t.Retryable, t.TransferRetryable = "error", message, false, retryable
	t.Code = "transfer_failed"
	if !retryable {
		t.Code = "invalid_file"
	}
	a.mu.Unlock()
}

func (a *uploadAPI) status(w http.ResponseWriter, r *http.Request) {
	if t := a.find(w, r); t != nil {
		a.reply(w, t)
	}
}

func (a *uploadAPI) complete(w http.ResponseWriter, r *http.Request) {
	t := a.find(w, r)
	if t == nil {
		return
	}
	state, err := a.verifySaved(r.Context(), t)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "尚未确认对象保存成功：" + describeSourceError(err)})
		return
	}
	if state == "absent" || state == "pending" {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "尚未确认对象保存成功：对象尚不存在"})
		return
	}
	a.reply(w, t)
}

// Verification never equates a disconnected browser with an absent original.
// S3 PUT is external to bijin, so a waiting memory task requires an object Stat.
func (a *uploadAPI) verifySaved(ctx context.Context, t *uploadTask) (string, error) {
	current := a.snapshot(t)
	if current.Saved {
		return "saved", nil
	}
	if current.Phase == "skipped" {
		return "skipped", nil
	}
	if current.Code == "invalid_file" {
		return "rejected", nil
	}
	if !a.sources.stillSource(t.key, t.src) {
		return "", errSourceNotConfigured
	}
	client, err := t.src.conn(ctx)
	if err != nil {
		return "", err
	}
	key, _ := t.src.objectKey(t.Path)
	object, err := client.StatObject(ctx, t.src.cfg.Bucket, key, minio.StatObjectOptions{})
	if err != nil {
		// "absent" lets the browser upload again, so it needs a confirmed answer.
		if err = t.src.confirmMissing(ctx, client, key, err); isNotFound(err) {
			return "absent", nil
		}
		return "", err
	}
	if object.Metadata.Get("X-Amz-Meta-Bijin-Upload") != t.ID {
		a.mu.Lock()
		if !t.Saved {
			t.Phase, t.Message = "skipped", "已存在同名文件，已跳过"
		}
		a.mu.Unlock()
		return "skipped", nil
	}
	if object.Size != t.size {
		a.failTransfer(t, "存储中的图片大小与上传记录不一致", false)
		return "rejected", nil
	}
	a.start(t)
	return "saved", nil
}

func (a *uploadAPI) verify(w http.ResponseWriter, r *http.Request) {
	t := a.find(w, r)
	if t == nil {
		return
	}
	state, err := a.verifySaved(r.Context(), t)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "尚未确认对象保存成功：" + describeSourceError(err)})
		return
	}
	current := a.snapshot(t)
	if current.Saved {
		state = "saved"
	}
	if current.Phase == "skipped" {
		state = "skipped"
	}
	writeJSON(w, http.StatusOK, map[string]any{"state": state, "task": current})
}

func (a *uploadAPI) start(t *uploadTask) {
	a.mu.Lock()
	if t.Phase == "processing" || t.Phase == "done" {
		a.mu.Unlock()
		return
	}
	t.Saved, t.Phase, t.Message, t.Retryable, t.TransferRetryable, t.Code = true, "processing", "", true, false, ""
	a.mu.Unlock()
	go func() {
		// No overall deadline: waiting for a generation slot behind a scan or
		// a burst of storage events is not a failure, and each read, decode
		// and encode inside has its own limit.
		result := a.scanner.photos.SyncKey(a.scanner.photos.repairCtx, t.key)
		err := result.Err
		if result.AlbumUsable {
			if err != nil {
				slog.Warn("upload wallpaper pending", "error_type", fmt.Sprintf("%T", err))
			}
			err = nil
		}
		if result.InvalidReason != "" {
			err = errors.New(result.InvalidReason)
		}
		if errors.Is(err, context.DeadlineExceeded) {
			err = errors.New("读取或处理这张图片超时，可以重试")
		}
		// Wallpapers put off while other photos were busy follow shortly.
		if err == nil && !result.AlbumUsable {
			switch {
			case result.Invalid:
				err = fmt.Errorf("图片无法完整解码，未进入图库；请检查原文件")
			case result.Missing:
				err = fmt.Errorf("保存的图片已不存在")
			default:
				err = fmt.Errorf("图片处理尚未完成")
				result.Retryable = true
			}
		}
		if err != nil {
			a.fail(t, "图片已保存，图库处理失败："+describeSourceError(err), result.Retryable)
			return
		}
		a.mu.Lock()
		t.Phase, t.Message = "done", "图片已进入图库"
		a.mu.Unlock()
	}()
}

func (a *uploadAPI) retry(w http.ResponseWriter, r *http.Request) {
	if t := a.find(w, r); t != nil {
		current := a.snapshot(t)
		if current.Phase != "error" || !current.Saved || !current.Retryable {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "该任务不能重试处理"})
			return
		}
		a.start(t)
		a.reply(w, t)
	}
}
