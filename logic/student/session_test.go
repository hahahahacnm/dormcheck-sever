package student

import (
	"dormcheck/database"
	"dormcheck/external/schoollogin"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestRunSignAttemptsRelogsInOnSessionExpiry(t *testing.T) {
	cookie := &http.Cookie{Name: "ct_vali", Value: "old"}
	expired := fmt.Errorf("%w（HTTP 302，跳转至 https://plat.swmu.edu.cn/Authentication/）", schoollogin.ErrSessionExpired)
	var submitCalls, refreshCalls int32
	var secondCookie string
	submit := func(cookies []*http.Cookie) (bool, string, error) {
		call := atomic.AddInt32(&submitCalls, 1)
		if call == 1 {
			return false, "", expired
		}
		secondCookie = cookies[0].Value
		return true, "", nil
	}
	refresh := func(stale string) ([]*http.Cookie, error) {
		atomic.AddInt32(&refreshCalls, 1)
		if stale == "" {
			t.Fatalf("stale cookie string was not passed to refresh")
		}
		return []*http.Cookie{{Name: "ct_vali", Value: "fresh"}}, nil
	}

	status, errMsg := runSignAttempts(&database.Task{ID: 1, StuID: "S1"}, []*http.Cookie{cookie}, "ct_vali=old", 2, submit, refresh)
	if status != "success" || errMsg != "" {
		t.Fatalf("got status=%q err=%q, want success", status, errMsg)
	}
	if submitCalls != 2 || refreshCalls != 1 {
		t.Fatalf("submitCalls=%d refreshCalls=%d, want 2 and 1", submitCalls, refreshCalls)
	}
	if secondCookie != "fresh" {
		t.Fatalf("retry used cookie %q, want fresh", secondCookie)
	}
}

func TestRunSignAttemptsStopsAfterRefreshLimit(t *testing.T) {
	expired := fmt.Errorf("%w（HTTP 302）", schoollogin.ErrSessionExpired)
	var submitCalls, refreshCalls int32
	submit := func([]*http.Cookie) (bool, string, error) {
		atomic.AddInt32(&submitCalls, 1)
		return false, "", expired
	}
	refresh := func(string) ([]*http.Cookie, error) {
		atomic.AddInt32(&refreshCalls, 1)
		return []*http.Cookie{{Name: "ct_vali", Value: "fresh"}}, nil
	}

	status, errMsg := runSignAttempts(&database.Task{ID: 2, StuID: "S2"}, []*http.Cookie{{Name: "ct_vali", Value: "old"}}, "ct_vali=old", 2, submit, refresh)
	if status != "failed" || !strings.Contains(errMsg, "仍无法恢复会话") {
		t.Fatalf("got status=%q err=%q, want bounded failure", status, errMsg)
	}
	if submitCalls != 3 || refreshCalls != 2 {
		t.Fatalf("submitCalls=%d refreshCalls=%d, want 3 and 2", submitCalls, refreshCalls)
	}
}

func TestRunSignAttemptsDoesNotReloginOnBusinessFailure(t *testing.T) {
	var refreshCalls int32
	submit := func([]*http.Cookie) (bool, string, error) {
		return false, "活动尚未开始", nil
	}
	refresh := func(string) ([]*http.Cookie, error) {
		atomic.AddInt32(&refreshCalls, 1)
		return nil, errors.New("should not be called")
	}

	status, errMsg := runSignAttempts(&database.Task{ID: 3, StuID: "S3"}, []*http.Cookie{{Name: "ct_vali", Value: "old"}}, "ct_vali=old", 2, submit, refresh)
	if status != "failed" || errMsg != "活动尚未开始" {
		t.Fatalf("got status=%q err=%q, want business failure", status, errMsg)
	}
	if refreshCalls != 0 {
		t.Fatalf("refresh called %d times, want 0", refreshCalls)
	}
}

func TestRunSignAttemptsReportsRefreshFailure(t *testing.T) {
	expired := fmt.Errorf("%w（HTTP 302）", schoollogin.ErrSessionExpired)
	submit := func([]*http.Cookie) (bool, string, error) {
		return false, "", expired
	}
	refresh := func(string) ([]*http.Cookie, error) {
		return nil, errors.New("登录失败: 用户名或密码错误")
	}

	status, errMsg := runSignAttempts(&database.Task{ID: 4, StuID: "S4"}, []*http.Cookie{{Name: "ct_vali", Value: "old"}}, "ct_vali=old", 2, submit, refresh)
	if status != "failed" || !strings.Contains(errMsg, "自动重新登录失败") || !strings.Contains(errMsg, "用户名或密码错误") {
		t.Fatalf("got status=%q err=%q, want refresh failure", status, errMsg)
	}
}

func TestRunSignAttemptsDoesNotReloginOnNetworkError(t *testing.T) {
	var refreshCalls int32
	submit := func([]*http.Cookie) (bool, string, error) {
		return false, "", errors.New("请求发送失败: i/o timeout")
	}
	refresh := func(string) ([]*http.Cookie, error) {
		atomic.AddInt32(&refreshCalls, 1)
		return nil, errors.New("should not be called")
	}

	status, errMsg := runSignAttempts(&database.Task{ID: 5, StuID: "S5"}, []*http.Cookie{{Name: "ct_vali", Value: "old"}}, "ct_vali=old", 2, submit, refresh)
	if status != "failed" || !strings.Contains(errMsg, "请求发送失败") {
		t.Fatalf("got status=%q err=%q, want network failure", status, errMsg)
	}
	if refreshCalls != 0 {
		t.Fatalf("refresh called %d times, want 0", refreshCalls)
	}
}

func TestRefreshStudentSessionConcurrentCallersLoginOnce(t *testing.T) {
	originalLoad, originalPersist, originalLogin := loadStudentRecord, persistStudentSession, loginStudentSession
	defer func() {
		loadStudentRecord, persistStudentSession, loginStudentSession = originalLoad, originalPersist, originalLogin
	}()

	var mu sync.Mutex
	records := map[string]*database.Student{
		"S1": {StuID: "S1", Password: "pwd", Cookies: "ct_vali=old", LastLogin: time.Now().Add(-time.Hour), Name: "张三"},
	}
	var loginCalls int32
	loadStudentRecord = func(stuID string) (*database.Student, error) {
		mu.Lock()
		defer mu.Unlock()
		record, ok := records[stuID]
		if !ok {
			return nil, errors.New("not found")
		}
		copy := *record
		return &copy, nil
	}
	persistStudentSession = func(stuID, expectedPassword, cookieStr string) error {
		mu.Lock()
		defer mu.Unlock()
		record := records[stuID]
		updated := *record
		updated.Cookies = cookieStr
		updated.LastLogin = time.Now()
		records[stuID] = &updated
		return nil
	}
	loginStudentSession = func(stuID, password string) ([]*http.Cookie, error) {
		atomic.AddInt32(&loginCalls, 1)
		time.Sleep(50 * time.Millisecond)
		return []*http.Cookie{{Name: "ct_vali", Value: "new"}}, nil
	}

	var wg sync.WaitGroup
	results := make(chan string, 5)
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cookies, _, err := RefreshStudentSession("S1", "ct_vali=old")
			if err != nil {
				results <- "error: " + err.Error()
				return
			}
			results <- cookies[0].Value
		}()
	}
	wg.Wait()
	close(results)
	for value := range results {
		if value != "new" {
			t.Fatalf("got cookie %q, want new", value)
		}
	}
	if loginCalls != 1 {
		t.Fatalf("login called %d times, want 1", loginCalls)
	}
}

func TestEnsureStudentSessionFreshSkipsRecentSession(t *testing.T) {
	originalLoad, originalLogin := loadStudentRecord, loginStudentSession
	originalPersist := persistStudentSession
	defer func() {
		loadStudentRecord, persistStudentSession, loginStudentSession = originalLoad, originalPersist, originalLogin
	}()

	loadStudentRecord = func(stuID string) (*database.Student, error) {
		return &database.Student{StuID: stuID, Password: "pwd", Cookies: "ct_vali=recent", LastLogin: time.Now()}, nil
	}
	loginStudentSession = func(stuID, password string) ([]*http.Cookie, error) {
		t.Fatalf("login should be skipped for a recent session")
		return nil, nil
	}
	persistStudentSession = func(stuID, expectedPassword, cookieStr string) error {
		t.Fatalf("persist should be skipped for a recent session")
		return nil
	}

	cookies, refreshed, err := EnsureStudentSessionFresh("S1", 30*time.Minute)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if refreshed || len(cookies) != 1 || cookies[0].Value != "recent" {
		t.Fatalf("got refreshed=%v cookies=%v, want recent cookies without login", refreshed, cookies)
	}
}
