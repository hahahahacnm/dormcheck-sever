package student

import (
	"dormcheck/config"
	"dormcheck/database"
	"dormcheck/external/schoollogin"
	"dormcheck/utils"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"
)

var ErrTaskAlreadyRunning = errors.New("任务正在执行，请稍后查看结果")
var ErrTaskResultNotSaved = errors.New("任务执行结果未能保存")

const TaskClaimStaleAfter = 5 * time.Minute

// ExecuteSignTask 执行一次签到任务，并更新状态和错误信息
func ExecuteSignTask(task *database.Task) error {
	return executeSignTaskLocked(task, false)
}

func ExecuteSignTaskNow(task *database.Task) error {
	return executeSignTaskLocked(task, true)
}

func executeSignTaskLocked(task *database.Task, manual bool) error {
	if err := EnsureStudentNotBanned(task.StuID); err != nil {
		return err
	}
	if err := EnsureStudentHasEligibleBinding(task.StuID); err != nil {
		return err
	}
	claimedAt := time.Now().UTC().Truncate(time.Microsecond)
	claim := database.DB.Model(&database.Task{}).
		Where("id = ? AND (running_at IS NULL OR running_at < ?)", task.ID, claimedAt.Add(-TaskClaimStaleAfter)).
		Update("running_at", claimedAt)
	if claim.Error != nil {
		return claim.Error
	}
	if claim.RowsAffected == 0 {
		return ErrTaskAlreadyRunning
	}
	defer func() {
		if err := database.DB.Model(&database.Task{}).Where("id = ? AND running_at = ?", task.ID, claimedAt).
			Update("running_at", nil).Error; err != nil {
			log.Printf("释放任务执行标记失败: task=%d: %v", task.ID, err)
		}
		if err := database.DB.Where("id = ? AND cancel_after_run = TRUE AND running_at IS NULL", task.ID).Delete(&database.Task{}).Error; err != nil {
			log.Printf("清理等待执行结束后取消的任务失败: task=%d: %v", task.ID, err)
		}
	}()
	if err := database.DB.First(task, task.ID).Error; err != nil {
		return err
	}
	if task.CancelAfterRun {
		return errors.New("该任务已被取消")
	}
	now := time.Now()
	if !IsTaskWithinExecutionWindow(*task, now) {
		return ErrManualRunOutsideWindow
	}
	account, accountErr := database.GetStudentByStuID(task.StuID)
	if accountErr != nil {
		return accountErr
	}
	if err := EnsureStudentNotBanned(task.StuID); err != nil {
		return err
	}
	if account.AuthStatus == "locked" {
		return errors.New("学生账号连续登录失败已达 7 天，任务已锁定；请重新验证学生账号")
	}
	if !manual {
		if !task.Enabled || (task.ActivityState != "" && task.ActivityState != "normal" && !task.ActivityOverride) ||
			task.ExecStatus == "success" || task.RetryCount >= config.GetInt("task_max_retries", 3)+1 ||
			(!task.ExecutedAt.IsZero() && now.Sub(task.ExecutedAt) < time.Minute) {
			return nil
		}
		if err := EnsureStudentCanEnableTasks(task.StuID); err != nil {
			return err
		}
	}
	return executeSignTask(task, manual)
}

func executeSignTask(task *database.Task, manual bool) error {
	var updateAndReturn = func(status string, errMsg string) error {
		now := time.Now()
		updates := map[string]interface{}{}
		if manual {
			updates["last_manual_at"] = now
			updates["last_manual_status"] = status
			updates["last_manual_error"] = errMsg
		}
		// A failed manual attempt must not change the automatic retry budget,
		// cooldown or a previous successful automatic result.
		if !manual || status == "success" {
			updates["exec_status"] = status
			updates["last_error"] = errMsg
			updates["executed_at"] = now
			task.ExecStatus, task.LastError, task.ExecutedAt = status, errMsg, now
		}
		if !manual {
			task.RetryCount++
			updates["retry_count"] = task.RetryCount
		}
		result := database.DB.Model(&database.Task{}).Where("id = ? AND running_at = ?", task.ID, task.RunningAt).Updates(updates)
		if result.Error != nil {
			return fmt.Errorf("%w: %v", ErrTaskResultNotSaved, result.Error)
		}
		if result.RowsAffected == 0 {
			return ErrTaskResultNotSaved
		}
		if manual {
			task.LastManualAt, task.LastManualStatus, task.LastManualError = &now, status, errMsg
		}

		// 成功不通知；仅在最后一次尝试仍失败时通知用户。
		if !manual && status == "failed" && task.RetryCount >= config.GetInt("task_max_retries", 3)+1 {
			var emails []string
			if err := database.DB.Table("users").Distinct("users.email").
				Joins("JOIN user_students ON user_students.user_id = users.id").
				Where("user_students.stu_id = ?", task.StuID).Pluck("users.email", &emails).Error; err != nil {
				log.Printf("查询签到失败通知用户失败: task=%d: %v", task.ID, err)
			}
			if task.NotifyEmail != "" {
				emails = append(emails, task.NotifyEmail)
			}
			go func(taskID uint, studentName, activityName, failure string, recipients []string, sentAt time.Time) {
				seen := map[string]bool{}
				for _, recipient := range recipients {
					if recipient == "" || seen[recipient] {
						continue
					}
					seen[recipient] = true
					if err := utils.SendSignResultEmail(recipient, studentName, activityName, false, failure, sentAt); err != nil {
						log.Printf("发送签到结果邮件失败: task=%d: %v", taskID, err)
					}
				}
			}(task.ID, task.Name, task.ActivityName, errMsg, emails, now)
		}

		if errMsg != "" {
			return fmt.Errorf("%s", errMsg)
		}
		return nil
	}

	// 查询学生信息
	var stu database.Student
	if err := database.DB.First(&stu, "stu_id = ?", task.StuID).Error; err != nil {
		return updateAndReturn("failed", fmt.Sprintf("找不到学号 %s 对应的学生信息", task.StuID))
	}

	cookieStr := strings.TrimSpace(stu.Cookies)
	var cookies []*http.Cookie
	var cookieErr error
	if cookieStr != "" {
		cookies, cookieErr = utils.DeserializeCookies(cookieStr)
		if cookieErr != nil {
			return updateAndReturn("failed", fmt.Sprintf("cookie 解析失败: %v", cookieErr))
		}
	}

	// Proactively refresh sessions older than the configured threshold so a
	// shortened upstream session TTL does not fail the scheduled sign-in.
	// A proactive refresh failure does not abort while an old cookie exists;
	// the old cookie is tried and reactive recovery runs if the platform
	// reports session expiry.
	var proactiveRefreshErr error
	if maxAgeMinutes := config.GetInt("session_refresh_before_sign_minutes", 30); maxAgeMinutes > 0 {
		freshCookies, refreshed, refreshErr := EnsureStudentSessionFresh(stu.StuID, time.Duration(maxAgeMinutes)*time.Minute)
		if refreshErr != nil {
			proactiveRefreshErr = refreshErr
			log.Printf("⚠️ 学号 %s 签到前刷新登录状态失败，将尝试使用现有 Cookie: %v", stu.StuID, refreshErr)
		} else if len(freshCookies) > 0 {
			cookies = freshCookies
			cookieStr = utils.SerializeCookies(cookies)
			if refreshed {
				log.Printf("🔄 学号 %s 已在签到前刷新登录状态", stu.StuID)
			}
		}
	}

	if cookieStr == "" || len(cookies) == 0 {
		if proactiveRefreshErr != nil {
			return updateAndReturn("failed", fmt.Sprintf("用户未登录或 Cookie 缺失，自动重新登录失败: %v", proactiveRefreshErr))
		}
		refreshedCookies, _, refreshErr := RefreshStudentSession(stu.StuID, "")
		if refreshErr != nil {
			return updateAndReturn("failed", fmt.Sprintf("用户未登录或 Cookie 缺失，自动重新登录失败: %v", refreshErr))
		}
		cookies = refreshedCookies
		cookieStr = utils.SerializeCookies(cookies)
	}

	submit := func(currentCookies []*http.Cookie) (bool, string, error) {
		return submitSignRequest(task, currentCookies)
	}
	refresh := func(staleCookies string) ([]*http.Cookie, error) {
		refreshedCookies, _, refreshErr := RefreshStudentSession(task.StuID, staleCookies)
		if refreshErr != nil {
			return nil, refreshErr
		}
		if len(refreshedCookies) == 0 {
			return nil, errors.New("重新登录未返回有效 Cookie")
		}
		return refreshedCookies, nil
	}
	status, errMsg := runSignAttempts(task, cookies, cookieStr, sessionRefreshAttempts(), submit, refresh)
	return updateAndReturn(status, errMsg)
}

func submitSignRequest(task *database.Task, cookies []*http.Cookie) (bool, string, error) {
	// 构造请求
	form := url.Values{
		"ActivityId":     {task.ActivityID},
		"ReasonText":     {""},
		"guidValue":      {""},
		"address":        {task.Address},
		"longitudeGaoDe": {fmt.Sprintf("%.6f", task.Longitude)},
		"latitudeGaoDe":  {fmt.Sprintf("%.5f", task.Latitude)},
		"RType":          {"1"},
	}
	req, err := http.NewRequest("POST", schoollogin.SubmitSigninURL, strings.NewReader(form.Encode()))
	if err != nil {
		return false, "", fmt.Errorf("请求构造失败: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", "Mozilla/5.0")

	// 添加 Cookie
	var cookieStrs []string
	for _, ck := range cookies {
		cookieStrs = append(cookieStrs, ck.Name+"="+ck.Value)
	}
	req.Header.Set("Cookie", strings.Join(cookieStrs, "; "))

	// 发送请求
	client := schoollogin.NewSchoolClient()
	resp, err := client.Do(req)
	if err != nil {
		return false, "", fmt.Errorf("请求发送失败: %w", err)
	}
	body, err := schoollogin.ReadPlatformResponse(resp)
	if err != nil {
		return false, "", err
	}

	// 解析响应
	var result map[string]interface{}
	if err := json.Unmarshal(body, &result); err != nil {
		return false, "", fmt.Errorf("响应解析失败: %w", err)
	}

	// 提取结果
	isOK, _ := result["isok"].(bool)
	msg, _ := result["msg"].(string)
	return isOK, msg, nil
}

type signSubmitFunc func(cookies []*http.Cookie) (isOK bool, msg string, err error)
type signRefreshFunc func(staleCookies string) ([]*http.Cookie, error)

// runSignAttempts submits a sign-in request and, when the upstream platform
// reports that the SSO session expired, refreshes the session and retries at
// most maxRefresh times. Non-session errors and business rejections are not
// retried with a new login.
func runSignAttempts(task *database.Task, cookies []*http.Cookie, cookieStr string, maxRefresh int, submit signSubmitFunc, refresh signRefreshFunc) (string, string) {
	if maxRefresh < 0 {
		maxRefresh = 0
	}
	var lastErr error
	for attempt := 0; attempt <= maxRefresh; attempt++ {
		isOK, msg, err := submit(cookies)
		if err == nil {
			if isOK || msg == "该活动已经签到成功" {
				return "success", ""
			}
			if strings.TrimSpace(msg) == "" {
				msg = "第三方平台未返回失败原因"
			}
			return "failed", msg
		}
		lastErr = err
		if !errors.Is(err, schoollogin.ErrSessionExpired) {
			return "failed", err.Error()
		}
		if attempt >= maxRefresh {
			break
		}
		log.Printf("🔄 任务 %d（学号 %s）登录状态已失效，正在自动重新登录并重试签到（第 %d 次）...", task.ID, task.StuID, attempt+1)
		refreshed, refreshErr := refresh(cookieStr)
		if refreshErr != nil {
			return "failed", fmt.Sprintf("%s；自动重新登录失败: %v", err.Error(), refreshErr)
		}
		if len(refreshed) == 0 {
			return "failed", fmt.Sprintf("%s；自动重新登录未返回有效 Cookie", err.Error())
		}
		cookies = refreshed
		cookieStr = utils.SerializeCookies(cookies)
	}
	if lastErr != nil {
		return "failed", fmt.Sprintf("%s；自动重新登录后仍无法恢复会话", lastErr.Error())
	}
	return "failed", "第三方平台未返回签到结果"
}
