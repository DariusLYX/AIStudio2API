package aistudio

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

type partialUploadFakeTransport struct {
	mu          sync.Mutex
	uploaded    []string
	deleted     []string
	firstDone   chan struct{}
	firstOnce   sync.Once
	blockSecond bool
}

func (f *partialUploadFakeTransport) Do(_ context.Context, req RPCRequest) (*RPCResponse, error) {
	hdr := http.Header{"Content-Type": []string{"application/json+protobuf"}}
	switch req.Method {
	case "GenerateAccessToken":
		return &RPCResponse{StatusCode: http.StatusOK, Header: hdr, Body: io.NopCloser(strings.NewReader(`["fake-token"]`))}, nil
	case "GetAppFolder":
		return &RPCResponse{StatusCode: http.StatusOK, Header: hdr, Body: io.NopCloser(strings.NewReader(`["folder-1"]`))}, nil
	default:
		return &RPCResponse{StatusCode: http.StatusOK, Header: hdr, Body: io.NopCloser(strings.NewReader(`[]`))}, nil
	}
}

func (f *partialUploadFakeTransport) UploadDrive(ctx context.Context, _ string, _ string, req UploadRequest) (FileRef, error) {
	if req.Name == "second.jpg" {
		f.mu.Lock()
		block := f.blockSecond
		f.mu.Unlock()
		if block {
			<-f.firstDone
			<-ctx.Done()
			return FileRef{}, ctx.Err()
		}
	}
	f.mu.Lock()
	f.uploaded = append(f.uploaded, req.Name)
	id := "drive-" + req.Name
	f.mu.Unlock()
	if req.Name == "first.jpg" {
		f.firstOnce.Do(func() { close(f.firstDone) })
	}
	return FileRef{ID: id, Name: req.Name, MIME: req.MIME}, nil
}

func (f *partialUploadFakeTransport) DownloadDrive(_ context.Context, _ string, _ string, _ string) (MediaStream, error) {
	return MediaStream{}, nil
}

func (f *partialUploadFakeTransport) DeleteDrive(_ context.Context, _ string, _ string, id string) error {
	f.mu.Lock()
	f.deleted = append(f.deleted, id)
	f.mu.Unlock()
	return nil
}

func TestUploadInlineMediaPersistsCompletedFileOnCancel(t *testing.T) {
	dir := t.TempDir()
	acc := &Account{
		ID:          "acct@example.com",
		StoragePath: filepath.Join(dir, "storage_state.json"),
		Config:      AccountConfig{Label: "acct@example.com", Enabled: true},
		State:       AccountReady,
		Models:      []Model{{ID: "gemini-4-argon", Methods: []string{"generateContent"}}},
	}
	pool := NewAccountPool([]*Account{acc}, 2)
	pool.SetUpstreamChannels([]Channel{ChannelPlayground})

	fake := &partialUploadFakeTransport{
		firstDone:   make(chan struct{}, 1),
		blockSecond: true,
	}
	client := NewClient(ClientOptions{Transport: fake})
	service := &PooledService{client: client, pool: pool}

	// 使用单张超过首轮异步内联阈值（inlineAsyncDriveImageMaxBytes）的两张大附件，确保首轮与重试单张未命中时均走同步 Drive 上传路径
	largeSize := int(inlineAsyncDriveImageMaxBytes) + 1
	contents := []Content{{
		Role: RoleUser,
		Parts: []Part{
			{DisplayName: "first.jpg", InlineData: NewBlob("image/jpeg", bytes.Repeat([]byte("A"), largeSize))},
			{DisplayName: "second.jpg", InlineData: NewBlob("image/jpeg", bytes.Repeat([]byte("B"), largeSize))},
		},
	}}

	// 第一次上传：第一张完成后客户端立即取消，第二张中止
	lease1, _, err := pool.TryAcquireFor(context.Background(), AccountSelection{AccountID: acc.ID})
	if err != nil || lease1 == nil {
		t.Fatalf("acquire 1: lease=%v err=%v", lease1, err)
	}
	reqCtx, cancel := context.WithCancel(context.Background())
	go func() {
		<-fake.firstDone
		// 稍等 ensure result 进入主循环或同时取消，两种时序均应保留已完成的 first.jpg
		cancel()
	}()
	_, _, uploadErr := service.UploadInlineMediaToLease(reqCtx, lease1, contents, nil, false)
	_ = lease1.Release()
	if uploadErr == nil {
		t.Fatal("期望取消导致首次上传返回错误")
	}
	fake.mu.Lock()
	if len(fake.deleted) != 0 {
		t.Fatalf("已成功上传的 first.jpg 不应被 Cleanup 删除，实际删除 %v", fake.deleted)
	}
	fake.blockSecond = false
	fake.uploaded = nil
	fake.mu.Unlock()

	// 第二次重试：first.jpg 应直接命中缓存，仅上传 second.jpg
	lease2, _, err := pool.TryAcquireFor(context.Background(), AccountSelection{AccountID: acc.ID})
	if err != nil || lease2 == nil {
		t.Fatalf("acquire 2: lease=%v err=%v", lease2, err)
	}
	rewritten, copies, err := service.UploadInlineMediaToLease(context.Background(), lease2, contents, nil, false)
	if err != nil {
		_ = lease2.Release()
		t.Fatalf("retry upload: %v", err)
	}
	_ = copies.Cleanup()
	_ = lease2.Release()

	fake.mu.Lock()
	uploadedOnRetry := append([]string(nil), fake.uploaded...)
	fake.mu.Unlock()
	if len(uploadedOnRetry) != 1 || uploadedOnRetry[0] != "second.jpg" {
		t.Fatalf("重试应仅上传未完成的 second.jpg，实际上传 %v", uploadedOnRetry)
	}
	if rewritten[0].Parts[0].File == nil || rewritten[0].Parts[0].File.ID != "drive-first.jpg" {
		t.Fatalf("期望 first.jpg 复用已缓存的 Drive ID，实际 %+v", rewritten[0].Parts[0].File)
	}
	if rewritten[0].Parts[1].File == nil || rewritten[0].Parts[1].File.ID != "drive-second.jpg" {
		t.Fatalf("期望 second.jpg 上传成功，实际 %+v", rewritten[0].Parts[1].File)
	}
}
