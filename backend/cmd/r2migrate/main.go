package main

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

const (
	// maxObjectSizeBytes 單一物件搬移記憶體保護上限（128 MiB）
	maxObjectSizeBytes int64 = 128 << 20
	minWorkers               = 1
	defaultWorkers           = 4
	maxWorkers               = 16
	verifiedOKMarker         = "MIGRATION_VERIFIED_OK"
)

var (
	// ErrSameSourceAndDestination 來源與目標指向同帳號同儲存桶，拒絕執行以防覆寫
	ErrSameSourceAndDestination = errors.New("source and destination point to the same R2 account and bucket")
	// ErrObjectTooLarge 物件超過安全記憶體搬移上限
	ErrObjectTooLarge = errors.New("object exceeds maximum safe migration size (128 MiB)")
	// ErrVerificationFailed 全量雙向校驗失敗
	ErrVerificationFailed = errors.New("migration verification failed")
)

// ReadOnlyS3API 僅允許讀取操作，用於來源桶以在編譯期杜絕任何寫入或刪除行為。
type ReadOnlyS3API interface {
	ListObjectsV2(ctx context.Context, params *s3.ListObjectsV2Input, optFns ...func(*s3.Options)) (*s3.ListObjectsV2Output, error)
	GetObject(ctx context.Context, params *s3.GetObjectInput, optFns ...func(*s3.Options)) (*s3.GetObjectOutput, error)
	HeadObject(ctx context.Context, params *s3.HeadObjectInput, optFns ...func(*s3.Options)) (*s3.HeadObjectOutput, error)
}

// S3API 定義可 Mock 的 S3 物件儲存介面（涵蓋 ListObjectsV2, GetObject, PutObject, HeadObject）。
// 刻意不包含 DeleteObject，確保工具全程不具備刪除任何 R2 物件之能力。
type S3API interface {
	ReadOnlyS3API
	PutObject(ctx context.Context, params *s3.PutObjectInput, optFns ...func(*s3.Options)) (*s3.PutObjectOutput, error)
}

// BucketConfig 儲存單一 R2 儲存桶連線資訊。
type BucketConfig struct {
	AccountID       string
	AccessKeyID     string
	SecretAccessKey string
	BucketName      string
	PublicURL       string
}

// String 遮罩敏感憑證，避免任何日誌或錯誤訊息意外輸出金鑰。
func (c BucketConfig) String() string {
	return fmt.Sprintf("BucketConfig{AccountID:%q, BucketName:%q, PublicURL:%q, AccessKeyID:***, SecretAccessKey:***}",
		c.AccountID, c.BucketName, c.PublicURL)
}

// MigrationConfig 儲存來源與目標 R2 儲存桶配置。
type MigrationConfig struct {
	Source      BucketConfig
	Destination BucketConfig
}

// Options 控制 CLI 執行行為。
type Options struct {
	DryRun           bool
	VerifyOnly       bool
	RewritePublicURL bool
	Workers          int
}

// ObjectSummary 描述列舉出的單一 R2 物件摘要。
type ObjectSummary struct {
	Key  string
	Size int64
	ETag string
}

// VerifyIssue 描述單一物件在雙向校驗時發現的異常。
type VerifyIssue struct {
	Key    string
	Reason string
}

// MigrationReport 彙整盤點、搬運與雙向校驗結果。
type MigrationReport struct {
	Mode               string
	SourceObjects      int64
	SourceBytes        int64
	CopiedObjects      int64
	CopiedBytes        int64
	RewrittenJSONCount int64
	DestinationObjects int64
	VerifiedObjects    int64
	VerifiedRewritten  int64
	Issues             []VerifyIssue
}

type rewrittenExpectation struct {
	Size int64
	MD5  string
	Data []byte
}

// Migrator 封裝 R2 跨桶搬遷與全量雙向校驗核心流程。
type Migrator struct {
	Config MigrationConfig
	Opts   Options
	Src    ReadOnlyS3API
	Dst    S3API
	Out    io.Writer
	ErrOut io.Writer
}

type clientFactoryFunc func(cfg BucketConfig) S3API

func newR2S3Client(cfg BucketConfig) S3API {
	endpoint := fmt.Sprintf("https://%s.r2.cloudflarestorage.com", cfg.AccountID)
	return s3.New(s3.Options{
		Region:       "auto",
		BaseEndpoint: aws.String(endpoint),
		Credentials:  credentials.NewStaticCredentialsProvider(cfg.AccessKeyID, cfg.SecretAccessKey, ""),
	})
}

func firstNonEmptyEnv(getenv func(string) string, keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(getenv(k)); v != "" {
			return v
		}
	}
	return ""
}

func sanitizeAccountID(raw string) string {
	clean := strings.TrimSpace(raw)
	clean = strings.TrimPrefix(clean, "https://")
	clean = strings.TrimPrefix(clean, "http://")
	clean = strings.Trim(clean, "/")
	return clean
}

func normalizePublicURL(raw string) string {
	clean := strings.TrimRight(strings.TrimSpace(raw), "/")
	if clean != "" && !strings.HasPrefix(clean, "http://") && !strings.HasPrefix(clean, "https://") {
		clean = "https://" + clean
	}
	return clean
}

// LoadMigrationConfigFromEnv 依規範從環境變數載入來源與目標 R2 配置。
func LoadMigrationConfigFromEnv(getenv func(string) string) MigrationConfig {
	srcAccount := sanitizeAccountID(firstNonEmptyEnv(getenv, "SRC_R2_ACCOUNT_ID", "R2_ACCOUNT_ID", "CF_R2_ACCOUNT_ID"))
	srcAccessKey := firstNonEmptyEnv(getenv, "SRC_R2_ACCESS_KEY_ID", "R2_ACCESS_KEY_ID", "CF_R2_ACCESS_KEY_ID")
	srcSecretKey := firstNonEmptyEnv(getenv, "SRC_R2_SECRET_ACCESS_KEY", "R2_SECRET_ACCESS_KEY", "CF_R2_SECRET_ACCESS_KEY")
	srcBucket := firstNonEmptyEnv(getenv, "SRC_R2_BUCKET_NAME", "R2_BUCKET_NAME", "CF_R2_BUCKET_NAME")
	srcPublicURL := normalizePublicURL(firstNonEmptyEnv(getenv, "SRC_R2_PUBLIC_URL", "R2_PUBLIC_URL", "CF_R2_PUBLIC_URL"))

	dstAccount := sanitizeAccountID(firstNonEmptyEnv(getenv, "DST_R2_ACCOUNT_ID"))
	if dstAccount == "" {
		// 若空則回退 SRC_R2_ACCOUNT_ID，支援同帳號跨桶搬遷
		dstAccount = srcAccount
	}
	dstAccessKey := firstNonEmptyEnv(getenv, "DST_R2_ACCESS_KEY_ID")
	dstSecretKey := firstNonEmptyEnv(getenv, "DST_R2_SECRET_ACCESS_KEY")
	dstBucket := firstNonEmptyEnv(getenv, "DST_R2_BUCKET_NAME")
	dstPublicURL := normalizePublicURL(firstNonEmptyEnv(getenv, "DST_R2_PUBLIC_URL"))

	return MigrationConfig{
		Source: BucketConfig{
			AccountID:       srcAccount,
			AccessKeyID:     srcAccessKey,
			SecretAccessKey: srcSecretKey,
			BucketName:      srcBucket,
			PublicURL:       srcPublicURL,
		},
		Destination: BucketConfig{
			AccountID:       dstAccount,
			AccessKeyID:     dstAccessKey,
			SecretAccessKey: dstSecretKey,
			BucketName:      dstBucket,
			PublicURL:       dstPublicURL,
		},
	}
}

func validatePublicURLValue(label, val string) error {
	if val == "" {
		return nil
	}
	if strings.ContainsAny(val, "\"\\\r\n\t ") {
		return fmt.Errorf("%s 包含非法空白或引號字元", label)
	}
	return nil
}

// ValidateConfig 校驗遷移參數、憑證完整性與同帳號同桶防呆紅線（絕不輸出任何金鑰值）。
func ValidateConfig(cfg MigrationConfig, opts Options, requireCredentials bool) error {
	if opts.DryRun && opts.VerifyOnly {
		return errors.New("--dry-run 與 --verify-only 不可同時啟用")
	}
	if opts.Workers < minWorkers || opts.Workers > maxWorkers {
		return fmt.Errorf("--workers 必須介於 %d 與 %d 之間（目前為 %d）", minWorkers, maxWorkers, opts.Workers)
	}

	srcAccount := sanitizeAccountID(cfg.Source.AccountID)
	srcBucket := strings.TrimSpace(cfg.Source.BucketName)
	dstAccount := sanitizeAccountID(cfg.Destination.AccountID)
	if dstAccount == "" {
		dstAccount = srcAccount
	}
	dstBucket := strings.TrimSpace(cfg.Destination.BucketName)

	if srcAccount == "" {
		return errors.New("缺少來源 R2 Account ID（請設定 SRC_R2_ACCOUNT_ID 或 R2_ACCOUNT_ID / CF_R2_ACCOUNT_ID）")
	}
	if srcBucket == "" {
		return errors.New("缺少來源 R2 Bucket Name（請設定 SRC_R2_BUCKET_NAME 或 R2_BUCKET_NAME / CF_R2_BUCKET_NAME）")
	}
	if requireCredentials {
		if strings.TrimSpace(cfg.Source.AccessKeyID) == "" || strings.TrimSpace(cfg.Source.SecretAccessKey) == "" {
			return errors.New("缺少來源 R2 存取憑證（請設定 SRC_R2_ACCESS_KEY_ID 與 SRC_R2_SECRET_ACCESS_KEY）")
		}
	}

	// 同帳號同桶防呆紅線（無論是否為 dry-run / verify-only 一律攔截）
	if dstBucket != "" && strings.EqualFold(srcAccount, dstAccount) && strings.EqualFold(srcBucket, dstBucket) {
		return fmt.Errorf("%w: account=%s bucket=%s", ErrSameSourceAndDestination, srcAccount, srcBucket)
	}

	if !opts.DryRun {
		if dstAccount == "" {
			return errors.New("缺少目標 R2 Account ID（請設定 DST_R2_ACCOUNT_ID）")
		}
		if dstBucket == "" {
			return errors.New("缺少目標 R2 Bucket Name（請設定 DST_R2_BUCKET_NAME）")
		}
		if requireCredentials {
			if strings.TrimSpace(cfg.Destination.AccessKeyID) == "" || strings.TrimSpace(cfg.Destination.SecretAccessKey) == "" {
				return errors.New("缺少目標 R2 存取憑證（請設定 DST_R2_ACCESS_KEY_ID 與 DST_R2_SECRET_ACCESS_KEY）")
			}
		}
	}

	if err := validatePublicURLValue("SRC_R2_PUBLIC_URL", normalizePublicURL(cfg.Source.PublicURL)); err != nil {
		return err
	}
	if err := validatePublicURLValue("DST_R2_PUBLIC_URL", normalizePublicURL(cfg.Destination.PublicURL)); err != nil {
		return err
	}

	return nil
}

func (m *Migrator) rewriteActive() (string, string, bool) {
	if !m.Opts.RewritePublicURL {
		return "", "", false
	}
	srcURL := normalizePublicURL(m.Config.Source.PublicURL)
	dstURL := normalizePublicURL(m.Config.Destination.PublicURL)
	if srcURL == "" || dstURL == "" || srcURL == dstURL {
		return "", "", false
	}
	return srcURL, dstURL, true
}

func isJSONKey(key string) bool {
	return strings.HasSuffix(strings.ToLower(strings.TrimSpace(key)), ".json")
}

func isURLContinuationByte(b byte) bool {
	return (b >= 'a' && b <= 'z') ||
		(b >= 'A' && b <= 'Z') ||
		(b >= '0' && b <= '9') ||
		b == '.' || b == '-' || b == '_'
}

// rewritePublicURLInJSON 在 .json 內容中精準將舊公開網域前綴替換為新公開網域前綴。
// 會檢查邊界字元以避免誤改近似前綴（如 https://pub-old.r2.dev.evil.com），並在替換後驗證 JSON 合法性。
func rewritePublicURLInJSON(data []byte, srcBase, dstBase string) ([]byte, bool, error) {
	srcPrefix := []byte(normalizePublicURL(srcBase))
	dstPrefix := []byte(normalizePublicURL(dstBase))
	if len(srcPrefix) == 0 || len(dstPrefix) == 0 || bytes.Equal(srcPrefix, dstPrefix) {
		return data, false, nil
	}
	if !bytes.Contains(data, srcPrefix) {
		return data, false, nil
	}

	var out bytes.Buffer
	out.Grow(len(data))
	replaced := false
	i := 0
	for i < len(data) {
		idx := bytes.Index(data[i:], srcPrefix)
		if idx < 0 {
			out.Write(data[i:])
			break
		}
		matchStart := i + idx
		matchEnd := matchStart + len(srcPrefix)
		out.Write(data[i:matchStart])

		// 確認後接字元不是主機名稱或路徑名稱的延續字元
		if matchEnd < len(data) && isURLContinuationByte(data[matchEnd]) {
			out.Write(srcPrefix)
		} else {
			out.Write(dstPrefix)
			replaced = true
		}
		i = matchEnd
	}

	if !replaced {
		return data, false, nil
	}

	rewritten := out.Bytes()
	if json.Valid(data) && !json.Valid(rewritten) {
		return nil, false, errors.New("重寫 publicUrl 後導致 JSON 格式無效")
	}
	return rewritten, true, nil
}

func normalizeETag(etag string) string {
	return strings.ToLower(strings.Trim(strings.TrimSpace(etag), `"`))
}

func md5Hex(data []byte) string {
	sum := md5.Sum(data)
	return hex.EncodeToString(sum[:])
}

func cloneMetadata(src map[string]string) map[string]string {
	if len(src) == 0 {
		return nil
	}
	dst := make(map[string]string, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

func listAllObjects(ctx context.Context, client ReadOnlyS3API, bucket string) ([]ObjectSummary, error) {
	var all []ObjectSummary
	var continuationToken *string
	seenTokens := make(map[string]struct{})

	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		input := &s3.ListObjectsV2Input{
			Bucket: aws.String(bucket),
		}
		if continuationToken != nil {
			input.ContinuationToken = continuationToken
		}

		output, err := client.ListObjectsV2(ctx, input)
		if err != nil {
			return nil, fmt.Errorf("列舉儲存桶 %q 物件失敗: %w", bucket, err)
		}

		for _, obj := range output.Contents {
			key := aws.ToString(obj.Key)
			if key == "" {
				return nil, fmt.Errorf("儲存桶 %q 回傳空 Key 物件", bucket)
			}
			all = append(all, ObjectSummary{
				Key:  key,
				Size: aws.ToInt64(obj.Size),
				ETag: aws.ToString(obj.ETag),
			})
		}

		if aws.ToBool(output.IsTruncated) {
			nextToken := aws.ToString(output.NextContinuationToken)
			if nextToken == "" {
				return nil, fmt.Errorf("儲存桶 %q 分頁標記為 IsTruncated 但缺少 NextContinuationToken", bucket)
			}
			if _, dup := seenTokens[nextToken]; dup {
				return nil, fmt.Errorf("儲存桶 %q 分頁偵測到重複 NextContinuationToken", bucket)
			}
			seenTokens[nextToken] = struct{}{}
			continuationToken = aws.String(nextToken)
		} else {
			break
		}
	}

	sort.Slice(all, func(i, j int) bool {
		return all[i].Key < all[j].Key
	})
	return all, nil
}

func readObjectBounded(ctx context.Context, client ReadOnlyS3API, bucket, key string, expectedMaxSize int64) ([]byte, *s3.GetObjectOutput, error) {
	resp, err := client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		return nil, nil, fmt.Errorf("讀取物件 %q 失敗: %w", key, err)
	}
	defer resp.Body.Close()

	if resp.ContentLength != nil && *resp.ContentLength > expectedMaxSize {
		return nil, nil, fmt.Errorf("%w: key=%s size=%d", ErrObjectTooLarge, key, *resp.ContentLength)
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, expectedMaxSize+1))
	if err != nil {
		return nil, nil, fmt.Errorf("讀取物件 %q 內容串流失敗: %w", key, err)
	}
	if int64(len(data)) > expectedMaxSize {
		return nil, nil, fmt.Errorf("%w: key=%s read>%d", ErrObjectTooLarge, key, expectedMaxSize)
	}
	return data, resp, nil
}

func runConcurrent(ctx context.Context, workers int, items []ObjectSummary, fn func(ObjectSummary)) {
	if len(items) == 0 {
		return
	}
	concurrency := workers
	if concurrency > len(items) {
		concurrency = len(items)
	}
	if concurrency < 1 {
		concurrency = 1
	}

	jobs := make(chan ObjectSummary, len(items))
	var wg sync.WaitGroup
	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for item := range jobs {
				if ctx.Err() != nil {
					return
				}
				fn(item)
			}
		}()
	}

	for _, item := range items {
		if ctx.Err() != nil {
			break
		}
		jobs <- item
	}
	close(jobs)
	wg.Wait()
}

func (m *Migrator) outWriter() io.Writer {
	if m.Out != nil {
		return m.Out
	}
	return io.Discard
}

// Run 依據 Options 執行 dry-run 盤點、verify-only 校驗，或完整搬運＋全量雙向校驗。
func (m *Migrator) Run(ctx context.Context) (*MigrationReport, error) {
	if err := ValidateConfig(m.Config, m.Opts, false); err != nil {
		return nil, err
	}
	if m.Src == nil {
		return nil, errors.New("來源 R2 客戶端未初始化")
	}
	if !m.Opts.DryRun && m.Dst == nil {
		return nil, errors.New("目標 R2 客戶端未初始化")
	}

	switch {
	case m.Opts.DryRun:
		return m.runDryRun(ctx)
	case m.Opts.VerifyOnly:
		return m.runVerify(ctx, nil)
	default:
		return m.runCopyAndVerify(ctx)
	}
}

func (m *Migrator) runDryRun(ctx context.Context) (*MigrationReport, error) {
	srcObjects, err := listAllObjects(ctx, m.Src, m.Config.Source.BucketName)
	if err != nil {
		return nil, err
	}

	report := &MigrationReport{
		Mode:          "dry-run",
		SourceObjects: int64(len(srcObjects)),
	}

	srcPubURL, dstPubURL, canRewrite := m.rewriteActive()
	var jsonCandidates []ObjectSummary
	for _, obj := range srcObjects {
		report.SourceBytes += obj.Size
		if obj.Size > maxObjectSizeBytes {
			return nil, fmt.Errorf("%w: key=%s size=%d", ErrObjectTooLarge, obj.Key, obj.Size)
		}
		if canRewrite && isJSONKey(obj.Key) {
			jsonCandidates = append(jsonCandidates, obj)
		}
	}

	var rewrittenCount atomic.Int64
	var errMu sync.Mutex
	var firstErr error

	runConcurrent(ctx, m.Opts.Workers, jsonCandidates, func(obj ObjectSummary) {
		data, _, readErr := readObjectBounded(ctx, m.Src, m.Config.Source.BucketName, obj.Key, maxObjectSizeBytes)
		if readErr != nil {
			errMu.Lock()
			if firstErr == nil {
				firstErr = readErr
			}
			errMu.Unlock()
			return
		}
		_, changed, rwErr := rewritePublicURLInJSON(data, srcPubURL, dstPubURL)
		if rwErr != nil {
			errMu.Lock()
			if firstErr == nil {
				firstErr = fmt.Errorf("JSON 物件 %q 預檢重寫失敗: %w", obj.Key, rwErr)
			}
			errMu.Unlock()
			return
		}
		if changed {
			rewrittenCount.Add(1)
		}
	})

	if firstErr != nil {
		return nil, firstErr
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	report.RewrittenJSONCount = rewrittenCount.Load()
	fmt.Fprintf(m.outWriter(),
		"[DRY-RUN] 來源桶=%s 物件總數=%d 總位元組=%d 將重寫 publicUrl 的 JSON 檔數=%d（未寫入目標桶）\n",
		m.Config.Source.BucketName,
		report.SourceObjects,
		report.SourceBytes,
		report.RewrittenJSONCount,
	)
	return report, nil
}

func (m *Migrator) runCopyAndVerify(ctx context.Context) (*MigrationReport, error) {
	srcObjects, err := listAllObjects(ctx, m.Src, m.Config.Source.BucketName)
	if err != nil {
		return nil, err
	}

	var totalSrcBytes int64
	for _, obj := range srcObjects {
		totalSrcBytes += obj.Size
		if obj.Size > maxObjectSizeBytes {
			return nil, fmt.Errorf("%w: key=%s size=%d", ErrObjectTooLarge, obj.Key, obj.Size)
		}
	}

	srcPubURL, dstPubURL, canRewrite := m.rewriteActive()

	var copiedObjects atomic.Int64
	var copiedBytes atomic.Int64
	var rewrittenCount atomic.Int64

	var mu sync.Mutex
	rewrittenMap := make(map[string]rewrittenExpectation)
	var copyErrors []string

	runConcurrent(ctx, m.Opts.Workers, srcObjects, func(obj ObjectSummary) {
		data, getOut, readErr := readObjectBounded(ctx, m.Src, m.Config.Source.BucketName, obj.Key, maxObjectSizeBytes)
		if readErr != nil {
			mu.Lock()
			copyErrors = append(copyErrors, readErr.Error())
			mu.Unlock()
			return
		}

		payload := data
		wasRewritten := false
		if canRewrite && isJSONKey(obj.Key) {
			rewrittenData, changed, rwErr := rewritePublicURLInJSON(data, srcPubURL, dstPubURL)
			if rwErr != nil {
				mu.Lock()
				copyErrors = append(copyErrors, fmt.Errorf("重寫 %q 失敗: %w", obj.Key, rwErr).Error())
				mu.Unlock()
				return
			}
			if changed {
				payload = rewrittenData
				wasRewritten = true
			}
		}

		expectedMD5 := md5Hex(payload)
		putInput := &s3.PutObjectInput{
			Bucket:        aws.String(m.Config.Destination.BucketName),
			Key:           aws.String(obj.Key),
			Body:          bytes.NewReader(payload),
			ContentLength: aws.Int64(int64(len(payload))),
		}
		if getOut != nil {
			if ct := aws.ToString(getOut.ContentType); ct != "" {
				putInput.ContentType = aws.String(ct)
			}
			if cc := aws.ToString(getOut.CacheControl); cc != "" {
				putInput.CacheControl = aws.String(cc)
			}
			if len(getOut.Metadata) > 0 {
				putInput.Metadata = cloneMetadata(getOut.Metadata)
			}
		}

		putOut, putErr := m.Dst.PutObject(ctx, putInput)
		if putErr != nil {
			mu.Lock()
			copyErrors = append(copyErrors, fmt.Errorf("寫入目標物件 %q 失敗: %w", obj.Key, putErr).Error())
			mu.Unlock()
			return
		}
		if putOut != nil && putOut.ETag != nil {
			if gotETag := normalizeETag(*putOut.ETag); gotETag != "" && gotETag != expectedMD5 {
				mu.Lock()
				copyErrors = append(copyErrors, fmt.Errorf("寫入目標物件 %q 後 ETag 不符: 預期=%s 實際=%s", obj.Key, expectedMD5, gotETag).Error())
				mu.Unlock()
				return
			}
		}

		copiedObjects.Add(1)
		copiedBytes.Add(int64(len(payload)))
		if wasRewritten {
			rewrittenCount.Add(1)
			mu.Lock()
			rewrittenMap[obj.Key] = rewrittenExpectation{
				Size: int64(len(payload)),
				MD5:  expectedMD5,
				Data: payload,
			}
			mu.Unlock()
		}
	})

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(copyErrors) > 0 {
		sort.Strings(copyErrors)
		return nil, fmt.Errorf("搬運階段發生 %d 筆錯誤，首筆: %s", len(copyErrors), copyErrors[0])
	}

	verifyReport, verifyErr := m.runVerify(ctx, rewrittenMap)
	if verifyReport != nil {
		verifyReport.Mode = "migrate+verify"
		verifyReport.SourceBytes = totalSrcBytes
		verifyReport.CopiedObjects = copiedObjects.Load()
		verifyReport.CopiedBytes = copiedBytes.Load()
		verifyReport.RewrittenJSONCount = rewrittenCount.Load()
	}
	if verifyErr != nil {
		return verifyReport, verifyErr
	}
	return verifyReport, nil
}

func (m *Migrator) resolveObjectMeta(ctx context.Context, client ReadOnlyS3API, bucket string, obj ObjectSummary) (int64, string, error) {
	etag := normalizeETag(obj.ETag)
	size := obj.Size
	if etag != "" {
		return size, etag, nil
	}
	headOut, err := client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(obj.Key),
	})
	if err != nil {
		return size, "", err
	}
	if headOut.ContentLength != nil {
		size = *headOut.ContentLength
	}
	return size, normalizeETag(aws.ToString(headOut.ETag)), nil
}

func (m *Migrator) runVerify(ctx context.Context, knownRewritten map[string]rewrittenExpectation) (*MigrationReport, error) {
	srcObjects, err := listAllObjects(ctx, m.Src, m.Config.Source.BucketName)
	if err != nil {
		return nil, err
	}
	dstObjects, err := listAllObjects(ctx, m.Dst, m.Config.Destination.BucketName)
	if err != nil {
		return nil, err
	}

	dstByKey := make(map[string]ObjectSummary, len(dstObjects))
	for _, obj := range dstObjects {
		dstByKey[obj.Key] = obj
	}

	var totalSrcBytes int64
	for _, obj := range srcObjects {
		totalSrcBytes += obj.Size
	}

	srcPubURL, dstPubURL, canRewrite := m.rewriteActive()

	var verifiedObjects atomic.Int64
	var verifiedRewritten atomic.Int64
	var issuesMu sync.Mutex
	var issues []VerifyIssue

	addIssue := func(key, reason string) {
		issuesMu.Lock()
		issues = append(issues, VerifyIssue{Key: key, Reason: reason})
		issuesMu.Unlock()
	}

	runConcurrent(ctx, m.Opts.Workers, srcObjects, func(srcObj ObjectSummary) {
		dstObj, exists := dstByKey[srcObj.Key]
		if !exists {
			addIssue(srcObj.Key, "目標桶缺少物件")
			return
		}

		dstSize, dstETag, dstHeadErr := m.resolveObjectMeta(ctx, m.Dst, m.Config.Destination.BucketName, dstObj)
		if dstHeadErr != nil {
			addIssue(srcObj.Key, fmt.Sprintf("目標桶 HeadObject 失敗: %v", dstHeadErr))
			return
		}

		// 判斷此物件是否屬於改寫過 publicUrl 的 JSON 物件
		var exp *rewrittenExpectation
		if knownRewritten != nil {
			if e, ok := knownRewritten[srcObj.Key]; ok {
				eCopy := e
				exp = &eCopy
			}
		} else if canRewrite && isJSONKey(srcObj.Key) {
			// verify-only 模式：獨立讀取來源 JSON 計算決定性改寫預期結果
			srcData, _, readErr := readObjectBounded(ctx, m.Src, m.Config.Source.BucketName, srcObj.Key, maxObjectSizeBytes)
			if readErr != nil {
				addIssue(srcObj.Key, fmt.Sprintf("校驗時讀取來源 JSON 失敗: %v", readErr))
				return
			}
			rewrittenData, changed, rwErr := rewritePublicURLInJSON(srcData, srcPubURL, dstPubURL)
			if rwErr != nil {
				addIssue(srcObj.Key, fmt.Sprintf("校驗時計算 JSON 改寫預期失敗: %v", rwErr))
				return
			}
			if changed {
				exp = &rewrittenExpectation{
					Size: int64(len(rewrittenData)),
					MD5:  md5Hex(rewrittenData),
					Data: rewrittenData,
				}
			}
		}

		if exp != nil {
			if dstSize != exp.Size {
				addIssue(srcObj.Key, fmt.Sprintf("改寫 JSON 大小不符: 預期=%d 實際=%d", exp.Size, dstSize))
				return
			}
			if dstETag == "" || dstETag != exp.MD5 {
				addIssue(srcObj.Key, fmt.Sprintf("改寫 JSON ETag 不符: 預期=%s 實際=%s", exp.MD5, dstETag))
				return
			}
			dstData, _, readDstErr := readObjectBounded(ctx, m.Dst, m.Config.Destination.BucketName, srcObj.Key, maxObjectSizeBytes)
			if readDstErr != nil {
				addIssue(srcObj.Key, fmt.Sprintf("讀取目標桶改寫 JSON 失敗: %v", readDstErr))
				return
			}
			if int64(len(dstData)) != exp.Size {
				addIssue(srcObj.Key, fmt.Sprintf("目標桶改寫 JSON 實際位元組數不符: 預期=%d 實際=%d", exp.Size, len(dstData)))
				return
			}
			if !json.Valid(dstData) {
				addIssue(srcObj.Key, "目標桶改寫 JSON 格式無效")
				return
			}
			if !bytes.Equal(dstData, exp.Data) {
				addIssue(srcObj.Key, "目標桶改寫 JSON 內容與預期不一致")
				return
			}
			verifiedRewritten.Add(1)
			verifiedObjects.Add(1)
			return
		}

		// 未改寫物件：嚴格比對 Size 與正規化 ETag（去雙引號比對）
		srcSize, srcETag, srcHeadErr := m.resolveObjectMeta(ctx, m.Src, m.Config.Source.BucketName, srcObj)
		if srcHeadErr != nil {
			addIssue(srcObj.Key, fmt.Sprintf("來源桶 HeadObject 失敗: %v", srcHeadErr))
			return
		}
		if dstSize != srcSize {
			addIssue(srcObj.Key, fmt.Sprintf("物件大小不符: 來源=%d 目標=%d", srcSize, dstSize))
			return
		}
		if srcETag == "" || dstETag == "" {
			addIssue(srcObj.Key, fmt.Sprintf("ETag 異常為空: 來源=%q 目標=%q", srcETag, dstETag))
			return
		}
		if dstETag != srcETag {
			addIssue(srcObj.Key, fmt.Sprintf("ETag 不符: 來源=%s 目標=%s", srcETag, dstETag))
			return
		}

		verifiedObjects.Add(1)
	})

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	sort.Slice(issues, func(i, j int) bool {
		return issues[i].Key < issues[j].Key
	})

	report := &MigrationReport{
		Mode:               "verify-only",
		SourceObjects:      int64(len(srcObjects)),
		SourceBytes:        totalSrcBytes,
		DestinationObjects: int64(len(dstObjects)),
		VerifiedObjects:    verifiedObjects.Load(),
		VerifiedRewritten:  verifiedRewritten.Load(),
		RewrittenJSONCount: verifiedRewritten.Load(),
		Issues:             issues,
	}

	if len(issues) > 0 {
		for _, issue := range issues {
			fmt.Fprintf(m.outWriter(), "[VERIFY-FAIL] key=%s reason=%s\n", issue.Key, issue.Reason)
		}
		return report, fmt.Errorf("%w: 共 %d 筆物件異常（首筆 key=%s: %s）",
			ErrVerificationFailed, len(issues), issues[0].Key, issues[0].Reason)
	}

	fmt.Fprintf(m.outWriter(),
		"[SUMMARY] src=%s dst=%s source_objects=%d source_bytes=%d dst_objects=%d verified=%d rewritten_json=%d\n",
		m.Config.Source.BucketName,
		m.Config.Destination.BucketName,
		report.SourceObjects,
		report.SourceBytes,
		report.DestinationObjects,
		report.VerifiedObjects,
		report.VerifiedRewritten,
	)
	fmt.Fprintln(m.outWriter(), verifiedOKMarker)
	return report, nil
}

func runCLI(
	ctx context.Context,
	args []string,
	getenv func(string) string,
	stdout io.Writer,
	stderr io.Writer,
	factory clientFactoryFunc,
) error {
	fs := flag.NewFlagSet("r2migrate", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var opts Options
	fs.BoolVar(&opts.DryRun, "dry-run", false, "僅盤點來源桶全部物件（總數、總位元組、將重寫 publicUrl 的 JSON 檔數），不寫入目標桶")
	fs.BoolVar(&opts.VerifyOnly, "verify-only", false, "僅執行全量雙向校驗，不寫入目標桶")
	fs.BoolVar(&opts.RewritePublicURL, "rewrite-public-url", true, "當來源與目標公開網址皆非空且不相等時，精準替換 .json 物件內的舊公開前綴")
	fs.IntVar(&opts.Workers, "workers", defaultWorkers, "併發搬運與校驗工作執行緒數（範圍 1..16）")

	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		// 拒絕位置參數且絕不印出參數內容，防範誤將機密明文傳入 CLI
		return errors.New("不接受任何位置參數；所有 R2 憑證必須透過環境變數提供")
	}

	cfg := LoadMigrationConfigFromEnv(getenv)
	if err := ValidateConfig(cfg, opts, true); err != nil {
		return err
	}

	srcClient := factory(cfg.Source)
	var dstClient S3API
	if !opts.DryRun {
		dstClient = factory(cfg.Destination)
	}

	migrator := &Migrator{
		Config: cfg,
		Opts:   opts,
		Src:    srcClient,
		Dst:    dstClient,
		Out:    stdout,
		ErrOut: stderr,
	}

	_, err := migrator.Run(ctx)
	return err
}

func main() {
	if err := runCLI(context.Background(), os.Args[1:], os.Getenv, os.Stdout, os.Stderr, newR2S3Client); err != nil {
		fmt.Fprintf(os.Stderr, "r2migrate error: %v\n", err)
		os.Exit(1)
	}
}
