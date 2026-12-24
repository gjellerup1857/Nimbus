package handler

import (
	"encoding/json"
	"net/http"
)

// writeJSON 以標準 UTF-8 JSON 格式回應指定 HTTP 狀態碼與內容
func writeJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// writeOK 以統一成功封裝 {"code": 0, "data": data} 回傳 HTTP 200
func writeOK(w http.ResponseWriter, data interface{}) {
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"code": 0,
		"data": data,
	})
}

// writeErr 以安全 JSON 序列化回傳錯誤訊息 {"error": msg}，徹底杜絕手工字串拼接注入
func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{
		"error": msg,
	})
}

// decodeJSON 限制請求主體最大位元組數並反序列化至目標結構
func decodeJSON(w http.ResponseWriter, r *http.Request, maxBytes int64, dst interface{}) error {
	if maxBytes > 0 {
		return json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBytes)).Decode(dst)
	}
	return json.NewDecoder(r.Body).Decode(dst)
}
