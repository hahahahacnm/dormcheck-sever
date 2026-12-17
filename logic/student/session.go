package student

import (
	"dormcheck/config"
	"dormcheck/database"
	"dormcheck/utils"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Hooks kept as variables so session recovery can be unit tested without a database.
var (
	loginStudentSession   = LoginWithoutBind
	loadStudentRecord     = func(stuID string) (*database.Student, error) { return database.GetStudentByStuID(stuID) }
	persistStudentSession = saveRefreshedStudentSession
)

var studentSessionLocks sync.Map

func lockStudentSession(stuID string) func() {
	value, _ := studentSessionLocks.LoadOrStore(stuID, &sync.Mutex{})
	mu := value.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

func sessionRefreshAttempts() int {
	attempts := config.GetInt("session_refresh_attempts", 2)
	if attempts < 0 {
		attempts = 0
	}
	if attempts > 5 {
		attempts = 5
	}
	return attempts
}

type sessionRefreshOptions struct {
	// staleCookies is the cookie string the caller found invalid. When the
	// database already contains different cookies, they are reused.
	staleCookies string
	// A non-zero maxAge skips login when the existing session is still fresh.
	maxAge time.Duration
	// A non-zero skipIfNewerThan skips login when another refresh already
	// updated last_login after the caller took its snapshot.
	skipIfNewerThan time.Time
	// recordCredentialFailure marks the account invalid after a credential
	// error. Optional proactive refreshes only log the failure.
	recordCredentialFailure bool
}

// RefreshStudentSession logs in with the stored password and persists the new
// cookies. Concurrent callers for the same student share the refreshed session.
func RefreshStudentSession(stuID, staleCookies string) ([]*http.Cookie, bool, error) {
	return refreshStudentSessionLocked(stuID, sessionRefreshOptions{staleCookies: staleCookies, recordCredentialFailure: true})
}

// EnsureStudentSessionFresh refreshes the session when last_login is older
// than maxAge. A non-positive maxAge leaves the current session untouched.
func EnsureStudentSessionFresh(stuID string, maxAge time.Duration) ([]*http.Cookie, bool, error) {
	if maxAge <= 0 {
		stu, err := loadStudentRecord(stuID)
		if err != nil {
			return nil, false, fmt.Errorf("读取学生账号失败: %w", err)
		}
		cookies, err := utils.DeserializeCookies(stu.Cookies)
		if err != nil {
			return nil, false, err
		}
		return cookies, false, nil
	}
	return refreshStudentSessionLocked(stuID, sessionRefreshOptions{maxAge: maxAge})
}

// RefreshStudentSessionFromSnapshot refreshes an account selected for the
// daily cookie refresh, skipping it if another process logged in meanwhile.
func RefreshStudentSessionFromSnapshot(stu database.Student) (bool, error) {
	_, refreshed, err := refreshStudentSessionLocked(stu.StuID, sessionRefreshOptions{skipIfNewerThan: stu.LastLogin, recordCredentialFailure: true})
	return refreshed, err
}

func refreshStudentSessionLocked(stuID string, opts sessionRefreshOptions) ([]*http.Cookie, bool, error) {
	unlock := lockStudentSession(stuID)
	defer unlock()

	current, err := loadStudentRecord(stuID)
	if err != nil {
		return nil, false, fmt.Errorf("读取学生账号失败: %w", err)
	}

	// Another goroutine already replaced the stale cookies while we waited.
	if opts.staleCookies != "" && current.Cookies != "" && current.Cookies != opts.staleCookies {
		cookies, err := utils.DeserializeCookies(current.Cookies)
		if err == nil && len(cookies) > 0 {
			return cookies, false, nil
		}
	}
	if opts.maxAge > 0 && !current.LastLogin.IsZero() && time.Since(current.LastLogin) < opts.maxAge {
		cookies, err := utils.DeserializeCookies(current.Cookies)
		if err == nil && len(cookies) > 0 {
			return cookies, false, nil
		}
	}
	if !opts.skipIfNewerThan.IsZero() && current.LastLogin.After(opts.skipIfNewerThan) && opts.staleCookies == "" && opts.maxAge <= 0 {
		return nil, false, nil
	}

	if strings.TrimSpace(current.Password) == "" {
		return nil, false, errors.New("缺少学生账号密码，无法自动刷新登录状态")
	}

	expectedPassword := current.Password
	cookies, loginErr := loginStudentSession(current.StuID, expectedPassword)
	if loginErr != nil || len(cookies) == 0 {
		failureMessage := "微学工登录未返回 Cookie"
		if loginErr != nil {
			failureMessage = loginErr.Error()
		}
		log.Printf("⚠️ 自动登录恢复失败: 学号=%s，错误=%s", current.StuID, failureMessage)
		if opts.recordCredentialFailure {
			HandleStudentLoginFailure(*current, failureMessage)
		}
		return nil, false, errors.New(failureMessage)
	}

	cookieStr := utils.SerializeCookies(cookies)
	if err := persistStudentSession(current.StuID, expectedPassword, cookieStr); err != nil {
		log.Printf("❌ 保存刷新后的登录状态失败: 学号=%s，错误=%v", current.StuID, err)
		return nil, false, err
	}
	log.Printf("✅ 学号 %s 登录状态已刷新", current.StuID)
	return cookies, true, nil
}

func saveRefreshedStudentSession(stuID, expectedPassword, cookieStr string) error {
	var restored int64
	err := database.DB.Transaction(func(tx *gorm.DB) error {
		var current database.Student
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&current, "stu_id = ?", stuID).Error; err != nil {
			return err
		}
		if expectedPassword != "" && current.Password != expectedPassword {
			return errors.New("学生账号密码已更新，放弃保存旧登录会话")
		}
		current.Cookies = cookieStr
		current.LastLogin = time.Now()
		current.AuthStatus = "valid"
		current.AuthFailedAt = nil
		current.AuthError = ""
		current.AuthNoticeSentAt = nil
		if err := tx.Save(&current).Error; err != nil {
			return err
		}
		result := tx.Model(&database.Task{}).
			Where("stu_id = ? AND auth_auto_paused = TRUE AND activity_state = ?", stuID, "normal").
			Updates(map[string]interface{}{"enabled": true, "auth_auto_paused": false})
		if result.Error != nil {
			return result.Error
		}
		restored = result.RowsAffected
		return nil
	})
	if err != nil {
		return fmt.Errorf("保存登录会话失败: %w", err)
	}
	if restored > 0 {
		log.Printf("学生重新验证成功，已恢复学号 %s 的 %d 个任务", stuID, restored)
	}
	return nil
}

// HandleStudentLoginFailure records credential failures and notifies bound
// users. Transient network or captcha failures never mark an account invalid.
func HandleStudentLoginFailure(stu database.Student, failureMessage string) {
	if !IsStudentCredentialFailure(failureMessage) {
		return
	}
	shouldNotify, locked := recordStudentCredentialFailure(stu, failureMessage)
	if locked {
		LockTasksForInvalidStudent(stu.StuID)
	}
	if shouldNotify {
		sendStudentCredentialFailureNotice(stu, failureMessage)
	}
}

func IsStudentCredentialFailure(message string) bool {
	message = strings.ToLower(message)
	for _, keyword := range []string{
		"用户名或密码错误", "用户名或者密码错误", "账号或密码错误", "账户或密码错误", "用户不存在或密码错误",
		"密码错误", "密码不正确", "密码已过期", "密码过期", "密码过于简单", "账号不存在", "账户不存在", "用户不存在",
		"账号已锁定", "账户已锁定", "incorrect password", "invalid password", "incorrect username or password", "user does not exist",
	} {
		if strings.Contains(message, strings.ToLower(keyword)) {
			return true
		}
	}
	return false
}

// Record a credential failure once per student. Authentication mail is capped
// at once per local calendar day and stops when the continuous failure reaches
// seven days. The row lock makes duplicate refresh workers idempotent.
func recordStudentCredentialFailure(stu database.Student, failureMessage string) (shouldNotify, locked bool) {
	now := time.Now()
	err := database.DB.Transaction(func(tx *gorm.DB) error {
		var current database.Student
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&current, "stu_id = ?", stu.StuID).Error; err != nil {
			return err
		}
		// Ignore an old refresh result if the user has since reverified.
		if current.LastLogin.After(stu.LastLogin) {
			return nil
		}
		failedAt := current.AuthFailedAt
		if current.AuthStatus != "invalid" && current.AuthStatus != "locked" || failedAt == nil {
			failedAt = &now
			current.AuthFailedAt = failedAt
		}
		current.AuthError = failureMessage
		shouldNotify, locked = credentialFailurePolicy(now, *failedAt, current.AuthNoticeSentAt)
		if locked {
			current.AuthStatus = "locked"
		} else {
			current.AuthStatus = "invalid"
			if shouldNotify {
				current.AuthNoticeSentAt = &now
			}
		}
		return tx.Save(&current).Error
	})
	if err != nil {
		log.Printf("保存学生账号失效状态失败: 学号=%s，错误=%v", stu.StuID, err)
		return false, false
	}
	return shouldNotify, locked
}

func credentialFailurePolicy(now, failedAt time.Time, lastNotice *time.Time) (notify, lock bool) {
	if now.Sub(failedAt) >= 7*24*time.Hour {
		return false, true
	}
	dayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	return lastNotice == nil || lastNotice.Before(dayStart), false
}

func sendStudentCredentialFailureNotice(stu database.Student, failureMessage string) {
	var bindings []database.UserStudent
	if err := database.DB.Where("stu_id = ?", stu.StuID).Find(&bindings).Error; err != nil {
		log.Printf("查询失效学生绑定关系失败: 学号=%s，错误=%v", stu.StuID, err)
		return
	}
	seen := make(map[int]struct{}, len(bindings))
	for _, binding := range bindings {
		if _, exists := seen[binding.UserID]; exists {
			continue
		}
		seen[binding.UserID] = struct{}{}
		var account database.User
		if err := database.DB.First(&account, binding.UserID).Error; err != nil {
			log.Printf("查询失效学生所属用户失败: UserID=%d，错误=%v", binding.UserID, err)
			continue
		}
		if err := utils.SendAccountErrorEmail(account.Email, stu.Name, stu.StuID, failureMessage, time.Now()); err != nil {
			log.Printf("学生账号失效邮件发送失败: UserID=%d，错误=%v", account.ID, err)
		} else {
			log.Printf("已发送学生账号失效提醒: UserID=%d，学号=%s", account.ID, stu.StuID)
		}
	}
}

func LockTasksForInvalidStudent(stuID string) {
	result := database.DB.Model(&database.Task{}).
		Where("stu_id = ? AND enabled = TRUE", stuID).
		Updates(map[string]interface{}{"enabled": false, "auth_auto_paused": true})
	if result.Error != nil {
		log.Printf("锁定失效学生任务失败: %s: %v", stuID, result.Error)
		return
	}
	if result.RowsAffected > 0 {
		log.Printf("已锁定学号 %s 的 %d 个任务", stuID, result.RowsAffected)
	}
}
