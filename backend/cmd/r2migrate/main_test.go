package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

type mockObject struct {
	Data         []byte
	Size         int64
	ETag         string
	ContentType  string
	CacheControl string
	Metadata     map[string]string
}

type mockS3Client struct {
	mu       sync.RWMutex
	bucket   string
	pageSize int
	objects  map[string]*mockObject
	putCalls int
	getCalls int
}

func newMockS3Client(bucket string, pageSize int) *mockS3Client {
	if pageSize <= 0 {
		pageSize = 1000
	}
	return &mockS3Client{
		bucket:   bucket,
		pageSize: pageSize,
		objects:  make(map[string]*mockObject),
	}
}

func (m *mockS3Client) seed(key string, data []byte, contentType, cacheControl string, meta map[string]string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	copied := append([]byte(nil), data...)
	m.objects[key] = &mockObject{
		Data:         copied,
		Size:         int64(len(copied)),
		ETag:         fmt.Sprintf(`"%s"`, md5Hex(copied)),
		ContentType:  contentType,
		CacheControl: cacheControl,
		Metadata:     cloneMetadata(meta),
	}
}

func (m *mockS3Client) snapshot() map[string]mockObject {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make(map[string]mockObject, len(m.objects))
	for k, v := range m.objects {
		out[k] = mockObject{
			Data:         append([]byte(nil), v.Data...),
			Size:         v.Size,
			ETag:         v.ETag,
			ContentType:  v.ContentType,
			CacheControl: v.CacheControl,
			Metadata:     cloneMetadata(v.Metadata),
		}
	}
	return out
}

func (m *mockS3Client) getPutCalls() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.putCalls
}

func (m *mockS3Client) deleteKeyForTest(key string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.objects, key)
}

func (m *mockS3Client) corruptKeyForTest(key string, newData []byte) {
	m.mu.Lock()
	defer m.mu.Unlock()
	obj, ok := m.objects[key]
	if !ok {
		return
	}
	copied := append([]byte(nil), newData...)
	obj.Data = copied
	obj.Size = int64(len(copied))
	obj.ETag = fmt.Sprintf(`"%s"`, md5Hex(copied))
}

func (m *mockS3Client) ListObjectsV2(ctx context.Context, params *s3.ListObjectsV2Input, _ ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()

	if aws.ToString(params.Bucket) != m.bucket {
		return nil, fmt.Errorf("unexpected bucket: got %q want %q", aws.ToString(params.Bucket), m.bucket)
	}

	keys := make([]string, 0, len(m.objects))
	for k := range m.objects {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	startIdx := 0
	if params.ContinuationToken != nil && *params.ContinuationToken != "" {
		parsed, err := strconv.Atoi(*params.ContinuationToken)
		if err != nil || parsed < 0 || parsed > len(keys) {
			return nil, fmt.Errorf("invalid continuation token: %q", *params.ContinuationToken)
		}
		startIdx = parsed
	}

	endIdx := startIdx + m.pageSize
	isTruncated := false
	var nextToken *string
	if endIdx < len(keys) {
		isTruncated = true
		nextToken = aws.String(strconv.Itoa(endIdx))
	} else {
		endIdx = len(keys)
	}

	contents := make([]types.Object, 0, endIdx-startIdx)
	for _, k := range keys[startIdx:endIdx] {
		obj := m.objects[k]
		contents = append(contents, types.Object{
			Key:  aws.String(k),
			Size: aws.Int64(obj.Size),
			ETag: aws.String(obj.ETag),
		})
	}

	return &s3.ListObjectsV2Output{
		Contents:              contents,
		IsTruncated:           aws.Bool(isTruncated),
		NextContinuationToken: nextToken,
	}, nil
}

func (m *mockS3Client) GetObject(ctx context.Context, params *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	if aws.ToString(params.Bucket) != m.bucket {
		return nil, fmt.Errorf("unexpected bucket: got %q want %q", aws.ToString(params.Bucket), m.bucket)
	}
	m.getCalls++
	key := aws.ToString(params.Key)
	obj, ok := m.objects[key]
	if !ok {
		return nil, fmt.Errorf("NoSuchKey: %s", key)
	}
	copied := append([]byte(nil), obj.Data...)
	out := &s3.GetObjectOutput{
		Body:          io.NopCloser(bytes.NewReader(copied)),
		ContentLength: aws.Int64(obj.Size),
		ETag:          aws.String(obj.ETag),
		Metadata:      cloneMetadata(obj.Metadata),
	}
	if obj.ContentType != "" {
		out.ContentType = aws.String(obj.ContentType)
	}
	if obj.CacheControl != "" {
		out.CacheControl = aws.String(obj.CacheControl)
	}
	return out, nil
}

func (m *mockS3Client) HeadObject(ctx context.Context, params *s3.HeadObjectInput, _ ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.RLock()
	defer m.mu.RUnlock()

	if aws.ToString(params.Bucket) != m.bucket {
		return nil, fmt.Errorf("unexpected bucket: got %q want %q", aws.ToString(params.Bucket), m.bucket)
	}
	key := aws.ToString(params.Key)
	obj, ok := m.objects[key]
	if !ok {
		return nil, fmt.Errorf("NotFound: %s", key)
	}
	out := &s3.HeadObjectOutput{
		ContentLength: aws.Int64(obj.Size),
		ETag:          aws.String(obj.ETag),
		Metadata:      cloneMetadata(obj.Metadata),
	}
	if obj.ContentType != "" {
		out.ContentType = aws.String(obj.ContentType)
	}
	if obj.CacheControl != "" {
		out.CacheControl = aws.String(obj.CacheControl)
	}
	return out, nil
}

func (m *mockS3Client) PutObject(ctx context.Context, params *s3.PutObjectInput, _ ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	data, err := io.ReadAll(params.Body)
	if err != nil {
		return nil, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if aws.ToString(params.Bucket) != m.bucket {
		return nil, fmt.Errorf("unexpected bucket: got %q want %q", aws.ToString(params.Bucket), m.bucket)
	}
	m.putCalls++
	key := aws.ToString(params.Key)
	etag := fmt.Sprintf(`"%s"`, md5Hex(data))
	m.objects[key] = &mockObject{
		Data:         data,
		Size:         int64(len(data)),
		ETag:         etag,
		ContentType:  aws.ToString(params.ContentType),
		CacheControl: aws.ToString(params.CacheControl),
		Metadata:     cloneMetadata(params.Metadata),
	}
	return &s3.PutObjectOutput{
		ETag: aws.String(etag),
	}, nil
}

func seedRealisticSourceBucket(src *mockS3Client, oldPublicURL string) {
	// 1. SQLite 二進位檔案（含 NUL 與高位元組）
	sqliteBytes := append([]byte("SQLite format 3\x00"), []byte{0x01, 0x02, 0xFE, 0xFF, 0x00, 0x42, 0x99}...)
	src.seed("system/vault.sqlite", sqliteBytes, "application/x-sqlite3", "private, max-age=3600", map[string]string{
		"backup-kind": "vault",
	})

	// 2. PNG 附件二進位檔案（刻意嵌入舊公開前綴位元組，驗證二進位絕不被重寫）
	pngBytes := append([]byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A}, []byte("raw-chunk:"+oldPublicURL+"/must-stay-binary")...)
	src.seed("users/alice@example.com/workspaces/ws-1/attachments/banner.png", pngBytes, "image/png", "private, max-age=3600", nil)

	// 3. 公開靜態 HTML 頁（保留 ContentType、CacheControl、Metadata 且不改寫位元組）
	htmlBytes := []byte("<!-- nraft-owner:ws-1:doc-1 -->\n<!doctype html><html><body><h1>Hello Nraft</h1></body></html>")
	src.seed("hello-nraft.html", htmlBytes, "text/html; charset=utf-8", "public, max-age=0, must-revalidate", map[string]string{
		"workspace-id": "ws-1",
		"doc-id":       "doc-1",
	})

	// 4. meta.json（含舊公開網址與相似但不同網域前綴）
	metaJSON := fmt.Sprintf(`{
  "id": "ws-1",
  "docMeta": {
    "doc-1": {
      "publicUrl": "%s/hello-nraft.html",
      "externalRef": "%s.evil.example/keep-me"
    }
  }
}`, oldPublicURL, oldPublicURL)
	src.seed("users/alice@example.com/workspaces/ws-1/meta.json", []byte(metaJSON), "application/json; charset=utf-8", "private, no-cache, no-store, must-revalidate", nil)

	// 5. docs/doc-1.json（內含多處舊公開網址）
	docJSON := fmt.Sprintf(`{
  "id": "doc-1",
  "title": "架構設計",
  "publicUrl": "%s/hello-nraft.html",
  "content": "![banner](%s/users/alice@example.com/workspaces/ws-1/attachments/banner.png)\nLink: %s"
}`, oldPublicURL, oldPublicURL, oldPublicURL)
	src.seed("users/alice@example.com/workspaces/ws-1/folders/folder-root/docs/doc-1.json", []byte(docJSON), "application/json; charset=utf-8", "private, no-cache, no-store, must-revalidate", nil)

	// 6. 不含舊公開網址的 JSON（應保持原位元組與 ETag，不計入重寫數）
	profileJSON := `{"email":"alice@example.com","role":"owner"}`
	src.seed("users/alice@example.com/profile.json", []byte(profileJSON), "application/json; charset=utf-8", "private, no-cache, no-store, must-revalidate", nil)
}

func TestR2Migrate_FullCopyAndVerify_PreservesBinaryAndRewritesPublicURL(t *testing.T) {
	const (
		oldPublicURL = "https://pub-old123.r2.dev"
		newPublicURL = "https://pub-new456.r2.dev"
		srcSecret    = "SUPER_SECRET_SRC_KEY_DO_NOT_LOG"
		dstSecret    = "SUPER_SECRET_DST_KEY_DO_NOT_LOG"
	)

	// pageSize=2 強制觸發多頁 ListObjectsV2 分頁搬運與校驗
	src := newMockS3Client("nraft-src-bucket", 2)
	dst := newMockS3Client("nraft-dst-bucket", 2)
	seedRealisticSourceBucket(src, oldPublicURL)
	srcBefore := src.snapshot()

	env := map[string]string{
		"SRC_R2_ACCOUNT_ID":        "acct-src-111",
		"SRC_R2_ACCESS_KEY_ID":     "AKIA_SRC_DO_NOT_LOG",
		"SRC_R2_SECRET_ACCESS_KEY": srcSecret,
		"SRC_R2_BUCKET_NAME":       "nraft-src-bucket",
		"SRC_R2_PUBLIC_URL":        oldPublicURL + "/", // 刻意帶尾斜線驗證正規化比對
		"DST_R2_ACCOUNT_ID":        "acct-dst-222",
		"DST_R2_ACCESS_KEY_ID":     "AKIA_DST_DO_NOT_LOG",
		"DST_R2_SECRET_ACCESS_KEY": dstSecret,
		"DST_R2_BUCKET_NAME":       "nraft-dst-bucket",
		"DST_R2_PUBLIC_URL":        newPublicURL + "/",
	}

	var stdout, stderr bytes.Buffer
	factory := func(cfg BucketConfig) S3API {
		if cfg.BucketName == "nraft-src-bucket" {
			return src
		}
		return dst
	}

	err := runCLI(
		context.Background(),
		[]string{"--workers=4", "--rewrite-public-url=true"},
		func(k string) string { return env[k] },
		&stdout,
		&stderr,
		factory,
	)
	if err != nil {
		t.Fatalf("完整搬遷與校驗預期成功，實際失敗: %v\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
	}

	outputText := stdout.String() + stderr.String()
	if !strings.Contains(stdout.String(), verifiedOKMarker) {
		t.Fatalf("輸出缺少 %s，實際輸出:\n%s", verifiedOKMarker, stdout.String())
	}
	// 驗證日誌零金鑰外洩
	for _, secret := range []string{"AKIA_SRC_DO_NOT_LOG", srcSecret, "AKIA_DST_DO_NOT_LOG", dstSecret} {
		if strings.Contains(outputText, secret) {
			t.Fatalf("輸出意外洩漏敏感金鑰 %q", secret)
		}
	}

	dstAfter := dst.snapshot()
	srcAfter := src.snapshot()

	// 1. 驗證來源桶毫髮無傷且完全零寫入
	if src.getPutCalls() != 0 {
		t.Fatalf("來源桶不應有任何 PutObject 呼叫，實際=%d", src.getPutCalls())
	}
	if len(srcAfter) != len(srcBefore) {
		t.Fatalf("來源桶物件數量遭變更: before=%d after=%d", len(srcBefore), len(srcAfter))
	}
	for k, beforeObj := range srcBefore {
		afterObj, ok := srcAfter[k]
		if !ok || !bytes.Equal(beforeObj.Data, afterObj.Data) || beforeObj.ETag != afterObj.ETag {
			t.Fatalf("來源桶物件 %q 遭到修改", k)
		}
	}

	// 2. 驗證目標桶 100% 物件皆存在
	if len(dstAfter) != len(srcBefore) {
		t.Fatalf("目標桶物件數不符: got=%d want=%d", len(dstAfter), len(srcBefore))
	}

	// 3. 驗證二進位與未改寫物件位元組、ETag、Header 與 Metadata 100% 一致
	unchangedKeys := []string{
		"system/vault.sqlite",
		"users/alice@example.com/workspaces/ws-1/attachments/banner.png",
		"hello-nraft.html",
		"users/alice@example.com/profile.json",
	}
	for _, k := range unchangedKeys {
		sObj := srcBefore[k]
		dObj, ok := dstAfter[k]
		if !ok {
			t.Fatalf("目標桶缺少物件 %q", k)
		}
		if !bytes.Equal(sObj.Data, dObj.Data) {
			t.Fatalf("物件 %q 位元組不一致", k)
		}
		if sObj.ETag != dObj.ETag {
			t.Fatalf("物件 %q ETag 不一致: src=%s dst=%s", k, sObj.ETag, dObj.ETag)
		}
		if sObj.ContentType != dObj.ContentType {
			t.Fatalf("物件 %q ContentType 未保留: src=%q dst=%q", k, sObj.ContentType, dObj.ContentType)
		}
		if sObj.CacheControl != dObj.CacheControl {
			t.Fatalf("物件 %q CacheControl 未保留: src=%q dst=%q", k, sObj.CacheControl, dObj.CacheControl)
		}
		if len(sObj.Metadata) != len(dObj.Metadata) {
			t.Fatalf("物件 %q Metadata 筆數不一致: src=%v dst=%v", k, sObj.Metadata, dObj.Metadata)
		}
		for mk, mv := range sObj.Metadata {
			if dObj.Metadata[mk] != mv {
				t.Fatalf("物件 %q Metadata[%q] 不一致: got=%q want=%q", k, mk, dObj.Metadata[mk], mv)
			}
		}
	}

	// 4. 驗證 meta.json 與 docs/doc-1.json 精準更新 publicUrl 且 JSON 合法，且不誤傷近似域名
	metaObj := dstAfter["users/alice@example.com/workspaces/ws-1/meta.json"]
	if !json.Valid(metaObj.Data) {
		t.Fatalf("目標 meta.json 不是合法 JSON: %s", string(metaObj.Data))
	}
	metaStr := string(metaObj.Data)
	if !strings.Contains(metaStr, newPublicURL+"/hello-nraft.html") {
		t.Fatalf("meta.json 未更新 publicUrl: %s", metaStr)
	}
	if !strings.Contains(metaStr, oldPublicURL+".evil.example/keep-me") {
		t.Fatalf("meta.json 誤改了近似前綴網域: %s", metaStr)
	}

	docObj := dstAfter["users/alice@example.com/workspaces/ws-1/folders/folder-root/docs/doc-1.json"]
	if !json.Valid(docObj.Data) {
		t.Fatalf("目標 doc-1.json 不是合法 JSON: %s", string(docObj.Data))
	}
	docStr := string(docObj.Data)
	if strings.Contains(docStr, oldPublicURL) {
		t.Fatalf("doc-1.json 仍殘留舊 publicUrl: %s", docStr)
	}
	if strings.Count(docStr, newPublicURL) != 3 {
		t.Fatalf("doc-1.json 新 publicUrl 出現次數預期 3，實際=%d: %s", strings.Count(docStr, newPublicURL), docStr)
	}
}

func TestR2Migrate_DryRunDoesNotWriteDestination(t *testing.T) {
	const (
		oldPublicURL = "https://pub-old123.r2.dev"
		newPublicURL = "https://pub-new456.r2.dev"
	)

	src := newMockS3Client("nraft-src-bucket", 3)
	dst := newMockS3Client("nraft-dst-bucket", 3)
	seedRealisticSourceBucket(src, oldPublicURL)

	var out bytes.Buffer
	m := &Migrator{
		Config: MigrationConfig{
			Source: BucketConfig{
				AccountID:  "acct-1",
				BucketName: "nraft-src-bucket",
				PublicURL:  oldPublicURL,
			},
			Destination: BucketConfig{
				AccountID:  "acct-2",
				BucketName: "nraft-dst-bucket",
				PublicURL:  newPublicURL,
			},
		},
		Opts: Options{
			DryRun:           true,
			RewritePublicURL: true,
			Workers:          4,
		},
		Src: src,
		Dst: dst,
		Out: &out,
	}

	report, err := m.Run(context.Background())
	if err != nil {
		t.Fatalf("dry-run 預期成功，實際失敗: %v", err)
	}
	if dst.getPutCalls() != 0 {
		t.Fatalf("dry-run 不可呼叫目標桶 PutObject，實際呼叫=%d", dst.getPutCalls())
	}
	if len(dst.snapshot()) != 0 {
		t.Fatalf("dry-run 後目標桶應維持為空，實際物件數=%d", len(dst.snapshot()))
	}
	if report.SourceObjects != 6 {
		t.Fatalf("dry-run 盤點總物件數預期 6，實際=%d", report.SourceObjects)
	}
	if report.SourceBytes <= 0 {
		t.Fatalf("dry-run 盤點總位元組預期 > 0，實際=%d", report.SourceBytes)
	}
	if report.RewrittenJSONCount != 2 {
		t.Fatalf("dry-run 預期將重寫 2 個 JSON 檔（meta.json 與 doc-1.json），實際=%d", report.RewrittenJSONCount)
	}
	if strings.Contains(out.String(), verifiedOKMarker) {
		t.Fatalf("dry-run 不應輸出 %s", verifiedOKMarker)
	}
}

func TestR2Migrate_RejectsSameAccountSameBucket(t *testing.T) {
	t.Run("同帳號同桶回退 DST_R2_ACCOUNT_ID 時拒絕執行", func(t *testing.T) {
		env := map[string]string{
			"R2_ACCOUNT_ID":            "acct-same-999",
			"R2_ACCESS_KEY_ID":         "src-ak",
			"R2_SECRET_ACCESS_KEY":     "src-sk",
			"R2_BUCKET_NAME":           "nraft-prod",
			"DST_R2_ACCESS_KEY_ID":     "dst-ak",
			"DST_R2_SECRET_ACCESS_KEY": "dst-sk",
			"DST_R2_BUCKET_NAME":       "nraft-prod",
		}
		var stdout, stderr bytes.Buffer
		factoryCalled := false
		err := runCLI(
			context.Background(),
			[]string{"--workers=2"},
			func(k string) string { return env[k] },
			&stdout,
			&stderr,
			func(cfg BucketConfig) S3API {
				factoryCalled = true
				return newMockS3Client(cfg.BucketName, 10)
			},
		)
		if !errors.Is(err, ErrSameSourceAndDestination) {
			t.Fatalf("預期回傳 ErrSameSourceAndDestination，實際=%v", err)
		}
		if factoryCalled {
			t.Fatalf("防呆攔截時不應建立任何 S3 客戶端")
		}
	})

	t.Run("同帳號同桶即使 dry-run 亦立即拒絕（含大小寫與 URL 前綴正規化）", func(t *testing.T) {
		src := newMockS3Client("nraft-prod", 10)
		m := &Migrator{
			Config: MigrationConfig{
				Source: BucketConfig{
					AccountID:  "https://ACCT-SAME-999/",
					BucketName: "nraft-prod",
				},
				Destination: BucketConfig{
					AccountID:  "acct-same-999",
					BucketName: "NRAFT-PROD",
				},
			},
			Opts: Options{
				DryRun:           true,
				RewritePublicURL: true,
				Workers:          2,
			},
			Src: src,
		}
		_, err := m.Run(context.Background())
		if !errors.Is(err, ErrSameSourceAndDestination) {
			t.Fatalf("預期回傳 ErrSameSourceAndDestination，實際=%v", err)
		}
	})
}

func TestR2Migrate_VerifyDetectsMissingOrCorruptedObject(t *testing.T) {
	const (
		oldPublicURL = "https://pub-old123.r2.dev"
		newPublicURL = "https://pub-new456.r2.dev"
	)

	setupMigrated := func(t *testing.T) (*mockS3Client, *mockS3Client, MigrationConfig) {
		t.Helper()
		src := newMockS3Client("src-bucket", 2)
		dst := newMockS3Client("dst-bucket", 2)
		seedRealisticSourceBucket(src, oldPublicURL)

		cfg := MigrationConfig{
			Source: BucketConfig{
				AccountID:  "acct-1",
				BucketName: "src-bucket",
				PublicURL:  oldPublicURL,
			},
			Destination: BucketConfig{
				AccountID:  "acct-2",
				BucketName: "dst-bucket",
				PublicURL:  newPublicURL,
			},
		}
		var out bytes.Buffer
		m := &Migrator{
			Config: cfg,
			Opts: Options{
				RewritePublicURL: true,
				Workers:          4,
			},
			Src: src,
			Dst: dst,
			Out: &out,
		}
		if _, err := m.Run(context.Background()); err != nil {
			t.Fatalf("初始搬遷應成功，實際失敗: %v", err)
		}
		return src, dst, cfg
	}

	t.Run("目標桶缺少 1 個物件必報錯", func(t *testing.T) {
		src, dst, cfg := setupMigrated(t)
		dst.deleteKeyForTest("hello-nraft.html")

		var out bytes.Buffer
		m := &Migrator{
			Config: cfg,
			Opts: Options{
				VerifyOnly:       true,
				RewritePublicURL: true,
				Workers:          4,
			},
			Src: src,
			Dst: dst,
			Out: &out,
		}
		report, err := m.Run(context.Background())
		if !errors.Is(err, ErrVerificationFailed) {
			t.Fatalf("缺少物件時校驗預期回傳 ErrVerificationFailed，實際=%v", err)
		}
		if strings.Contains(out.String(), verifiedOKMarker) {
			t.Fatalf("校驗失敗時絕對不可輸出 %s", verifiedOKMarker)
		}
		if report == nil || len(report.Issues) != 1 || report.Issues[0].Key != "hello-nraft.html" {
			t.Fatalf("預期回報 hello-nraft.html 缺失，實際 issues=%+v", report)
		}
	})

	t.Run("二進位物件同長度內容損毀（ETag 不符）必報錯", func(t *testing.T) {
		src, dst, cfg := setupMigrated(t)
		orig := dst.snapshot()["system/vault.sqlite"].Data
		tampered := append([]byte(nil), orig...)
		tampered[len(tampered)-1] ^= 0xFF // 保持相同長度但改變位元組與 ETag
		dst.corruptKeyForTest("system/vault.sqlite", tampered)

		var out bytes.Buffer
		m := &Migrator{
			Config: cfg,
			Opts: Options{
				VerifyOnly:       true,
				RewritePublicURL: true,
				Workers:          4,
			},
			Src: src,
			Dst: dst,
			Out: &out,
		}
		report, err := m.Run(context.Background())
		if !errors.Is(err, ErrVerificationFailed) {
			t.Fatalf("ETag 不符時校驗預期失敗，實際=%v", err)
		}
		if strings.Contains(out.String(), verifiedOKMarker) {
			t.Fatalf("校驗失敗時絕對不可輸出 %s", verifiedOKMarker)
		}
		if report == nil || len(report.Issues) != 1 || report.Issues[0].Key != "system/vault.sqlite" {
			t.Fatalf("預期回報 system/vault.sqlite ETag 異常，實際 issues=%+v", report)
		}
	})

	t.Run("物件大小不符必報錯", func(t *testing.T) {
		src, dst, cfg := setupMigrated(t)
		dst.corruptKeyForTest("users/alice@example.com/workspaces/ws-1/attachments/banner.png", []byte("truncated"))

		var out bytes.Buffer
		m := &Migrator{
			Config: cfg,
			Opts: Options{
				VerifyOnly:       true,
				RewritePublicURL: true,
				Workers:          4,
			},
			Src: src,
			Dst: dst,
			Out: &out,
		}
		_, err := m.Run(context.Background())
		if !errors.Is(err, ErrVerificationFailed) {
			t.Fatalf("物件大小不符時校驗預期失敗，實際=%v", err)
		}
		if strings.Contains(out.String(), verifiedOKMarker) {
			t.Fatalf("校驗失敗時絕對不可輸出 %s", verifiedOKMarker)
		}
	})

	t.Run("改寫後 JSON 若殘留舊內容或損毀必報錯", func(t *testing.T) {
		src, dst, cfg := setupMigrated(t)
		// 故意寫回未改寫的舊來源 meta.json
		srcMeta := src.snapshot()["users/alice@example.com/workspaces/ws-1/meta.json"].Data
		dst.corruptKeyForTest("users/alice@example.com/workspaces/ws-1/meta.json", srcMeta)

		var out bytes.Buffer
		m := &Migrator{
			Config: cfg,
			Opts: Options{
				VerifyOnly:       true,
				RewritePublicURL: true,
				Workers:          4,
			},
			Src: src,
			Dst: dst,
			Out: &out,
		}
		report, err := m.Run(context.Background())
		if !errors.Is(err, ErrVerificationFailed) {
			t.Fatalf("改寫 JSON 未如預期更新時校驗必報錯，實際=%v", err)
		}
		if strings.Contains(out.String(), verifiedOKMarker) {
			t.Fatalf("校驗失敗時絕對不可輸出 %s", verifiedOKMarker)
		}
		if report == nil || len(report.Issues) != 1 || report.Issues[0].Key != "users/alice@example.com/workspaces/ws-1/meta.json" {
			t.Fatalf("預期回報 meta.json 校驗失敗，實際 issues=%+v", report)
		}
	})

	t.Run("未損毀時獨立 --verify-only 通過並輸出 MIGRATION_VERIFIED_OK", func(t *testing.T) {
		src, dst, cfg := setupMigrated(t)

		var out bytes.Buffer
		m := &Migrator{
			Config: cfg,
			Opts: Options{
				VerifyOnly:       true,
				RewritePublicURL: true,
				Workers:          4,
			},
			Src: src,
			Dst: dst,
			Out: &out,
		}
		report, err := m.Run(context.Background())
		if err != nil {
			t.Fatalf("完好目標桶執行 verify-only 預期通過，實際失敗: %v", err)
		}
		if report.VerifiedObjects != 6 || report.VerifiedRewritten != 2 {
			t.Fatalf("預期校驗 6 筆物件含 2 筆改寫 JSON，實際=%+v", report)
		}
		if !strings.Contains(out.String(), verifiedOKMarker) {
			t.Fatalf("verify-only 通過時應輸出 %s，實際:\n%s", verifiedOKMarker, out.String())
		}
	})
}

func TestR2Migrate_EnvFallbacksAndCLIValidation(t *testing.T) {
	// 驗證 CF_R2_* 回退與 DST_R2_ACCOUNT_ID 同帳號回退
	env := map[string]string{
		"CF_R2_ACCOUNT_ID":         "cf-acct-001",
		"CF_R2_ACCESS_KEY_ID":      "cf-ak",
		"CF_R2_SECRET_ACCESS_KEY":  "cf-sk",
		"CF_R2_BUCKET_NAME":        "legacy-bucket",
		"CF_R2_PUBLIC_URL":         "pub-legacy.r2.dev/",
		"DST_R2_ACCESS_KEY_ID":     "dst-ak",
		"DST_R2_SECRET_ACCESS_KEY": "dst-sk",
		"DST_R2_BUCKET_NAME":       "new-bucket",
		"DST_R2_PUBLIC_URL":        "https://pub-new.r2.dev/",
	}
	cfg := LoadMigrationConfigFromEnv(func(k string) string { return env[k] })
	if cfg.Source.AccountID != "cf-acct-001" || cfg.Destination.AccountID != "cf-acct-001" {
		t.Fatalf("同帳號回退失敗: src=%q dst=%q", cfg.Source.AccountID, cfg.Destination.AccountID)
	}
	if cfg.Source.PublicURL != "https://pub-legacy.r2.dev" || cfg.Destination.PublicURL != "https://pub-new.r2.dev" {
		t.Fatalf("PublicURL 正規化失敗: src=%q dst=%q", cfg.Source.PublicURL, cfg.Destination.PublicURL)
	}
	if strings.Contains(cfg.Source.String(), "cf-ak") || strings.Contains(cfg.Source.String(), "cf-sk") {
		t.Fatalf("BucketConfig.String() 不可洩漏金鑰: %s", cfg.Source.String())
	}

	// 驗證 workers 範圍限制與拒絕位置參數
	var stdout, stderr bytes.Buffer
	if err := runCLI(context.Background(), []string{"--workers=32"}, func(k string) string { return env[k] }, &stdout, &stderr, newR2S3Client); err == nil {
		t.Fatalf("workers=32 超出上限 16 應回錯")
	}
	if err := runCLI(context.Background(), []string{"--dry-run", "--verify-only"}, func(k string) string { return env[k] }, &stdout, &stderr, newR2S3Client); err == nil {
		t.Fatalf("--dry-run 與 --verify-only 同時啟用應回錯")
	}
	if err := runCLI(context.Background(), []string{"unexpected-secret-arg"}, func(k string) string { return env[k] }, &stdout, &stderr, newR2S3Client); err == nil {
		t.Fatalf("不應允許 CLI 位置參數")
	} else if strings.Contains(err.Error(), "unexpected-secret-arg") {
		t.Fatalf("錯誤訊息不應回顯位置參數內容: %v", err)
	}
}
