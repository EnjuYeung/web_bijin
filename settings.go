package main

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
)

// settingsAPI manages the S3 sources stored in SQLite.
type settingsAPI struct {
	store   *store
	scanner *scanner
	sources *sourceSet
	mu      sync.Mutex
}

// storageInput is s3Config as the settings page sends it: unlike the stored
// config, it reads secretKey from JSON.
type storageInput struct {
	ID             int64  `json:"id"`
	Name           string `json:"name"`
	Endpoint       string `json:"endpoint"`
	Region         string `json:"region"`
	Bucket         string `json:"bucket"`
	Prefix         string `json:"prefix"`
	AccessKey      string `json:"accessKey"`
	SecretKey      string `json:"secretKey"`
	Addressing     string `json:"addressing"`
	ListV1         bool   `json:"listV1"`
	DirectOriginal bool   `json:"directOriginal"`
	PublicEndpoint string `json:"publicEndpoint"`
}

type storageView struct {
	s3Config
	HasSecret bool          `json:"hasSecret"`
	Photos    int           `json:"photos"`
	Broken    int           `json:"broken"`
	Status    *sourceStatus `json:"status"`
}

func (a *settingsAPI) get(w http.ResponseWriter, r *http.Request) {
	list, err := a.store.listStorages()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "读取设置失败"})
		return
	}
	counts, err := a.store.countByOwner()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "读取照片数量失败"})
		return
	}
	walls, err := a.store.wallpaperStats()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "读取壁纸数量失败"})
		return
	}
	// The recognition service card comes with the page, without its key.
	recognizer := recognizerView{}
	if c, ok, err := a.store.getRecognizer(); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "读取识别服务设置失败"})
		return
	} else if ok {
		recognizer = c.view()
	}
	statuses := a.scanner.sourceStatuses()
	status := func(id string) *sourceStatus {
		if st, ok := statuses[id]; ok {
			return &st
		}
		return nil
	}
	storages := make([]storageView, 0, len(list))
	for _, c := range list {
		id := storageSourceID(c.ID)
		storages = append(storages, storageView{s3Config: c, HasSecret: c.SecretKey != "", Photos: counts[id].OK, Broken: counts[id].Broken, Status: status(id)})
	}
	cfg := a.scanner.cfg
	writeJSON(w, http.StatusOK, map[string]any{
		"service":    service.snapshot(),
		"pool":       a.scanner.photos.thumbs.generation.use(),
		"storages":   storages,
		"scan":       a.scanner.snapshot(),
		"scanEvery":  int(cfg.ScanEvery.Seconds()),
		"events":     a.scanner.eventSnapshot(),
		"wallpapers": walls,
		"recognizer": recognizer,
	})
}

func (a *settingsAPI) create(w http.ResponseWriter, r *http.Request) {
	in, ok := readStorageInput(w, r)
	if !ok {
		return
	}
	in.ID = 0
	a.save(w, r, s3Config(in), http.StatusCreated)
}

func (a *settingsAPI) update(w http.ResponseWriter, r *http.Request) {
	id, ok := storageIDFromPath(w, r)
	if !ok {
		return
	}
	in, ok := readStorageInput(w, r)
	if !ok {
		return
	}
	existing, err := a.store.getStorage(id)
	if err != nil {
		writeStorageError(w, err)
		return
	}
	c := s3Config(in)
	c.ID = id
	if strings.TrimSpace(c.SecretKey) == "" {
		c.SecretKey = existing.SecretKey
	}
	a.save(w, r, c, http.StatusOK)
}

func (a *settingsAPI) save(w http.ResponseWriter, r *http.Request, c s3Config, code int) {
	c, err := c.normalize()
	if err == nil {
		err = checkClient(c)
	}
	if err == nil {
		src, e := newS3PhotoSource(c)
		if e == nil {
			e = src.checkBrowserAccess(r.Context(), r.Header.Get("Origin"))
		}
		if errors.Is(e, errOutsideAccess) {
			err = invalid("其他网站打不开分享的原图：请让存储的跨域配置允许任何来源的 GET 和 HEAD，并公开 ETag 和 Content-Range 响应头")
		} else if e != nil {
			err = invalid("浏览器无法直连对象存储，请核对公开地址、Region 和跨域配置")
		}
	}
	if err != nil {
		writeStorageError(w, err)
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	id, err := a.store.saveStorage(c)
	if err != nil {
		writeStorageError(w, err)
		return
	}
	c.ID = id
	a.reload()
	slog.Info("storage saved", "id", id, "name", c.Name, "endpoint", c.Endpoint, "bucket", c.Bucket)
	writeJSON(w, code, map[string]any{"storage": storageView{s3Config: c, HasSecret: true}})
}

func (a *settingsAPI) remove(w http.ResponseWriter, r *http.Request) {
	id, ok := storageIDFromPath(w, r)
	if !ok {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := a.store.deleteStorage(id); err != nil {
		writeStorageError(w, err)
		return
	}
	a.reload()
	slog.Info("storage deleted", "id", id)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// test checks a storage without saving it. Editing a saved storage may leave
// the secret empty to reuse the stored one.
func (a *settingsAPI) test(w http.ResponseWriter, r *http.Request) {
	in, ok := readStorageInput(w, r)
	if !ok {
		return
	}
	c := s3Config(in)
	if strings.TrimSpace(c.SecretKey) == "" && c.ID > 0 {
		existing, err := a.store.getStorage(c.ID)
		if err != nil {
			writeStorageError(w, err)
			return
		}
		c.SecretKey = existing.SecretKey
	}
	c, err := c.normalize()
	if err == nil {
		err = checkClient(c)
	}
	if err != nil {
		writeStorageError(w, err)
		return
	}
	src, err := newS3PhotoSource(c)
	if err != nil {
		writeStorageError(w, err)
		return
	}
	res, err := src.probe(r.Context(), 1000)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": describeSourceError(err)})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "images": res.Images, "checked": res.Checked, "more": res.More})
}

// reload applies the saved storages and starts a scan. Caller holds a.mu.
func (a *settingsAPI) reload() {
	list, err := a.store.listStorages()
	if err != nil {
		slog.Error("reload storages", "err", err)
		return
	}
	a.sources.useStorages(list)
	a.scanner.trigger()
}

// checkClient catches endpoints the S3 client library rejects before saving.
func checkClient(c s3Config) error {
	src, err := newS3PhotoSource(c)
	if err == nil {
		_, err = src.newClient("us-east-1")
	}
	if err != nil {
		return invalid("Endpoint 无法使用：%v", err)
	}
	return nil
}

func readStorageInput(w http.ResponseWriter, r *http.Request) (storageInput, bool) {
	var body struct {
		storageInput
		Direct *bool `json:"directOriginal"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求格式不正确"})
		return storageInput{}, false
	}
	if body.Direct != nil && !*body.Direct {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "原图只支持对象存储直连"})
		return storageInput{}, false
	}
	in := body.storageInput
	in.DirectOriginal = true
	return in, true
}

func storageIDFromPath(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "找不到这个对象存储"})
		return 0, false
	}
	return id, true
}

func writeStorageError(w http.ResponseWriter, err error) {
	var ue *userError
	switch {
	case errors.As(err, &ue):
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": ue.msg})
	case errors.Is(err, errStorageNotFound):
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "找不到这个对象存储，请刷新页面"})
	default:
		slog.Error("storage settings", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "保存失败，请查看容器日志"})
	}
}
