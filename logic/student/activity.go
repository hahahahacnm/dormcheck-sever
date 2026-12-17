package student

import (
	"dormcheck/database"
	"dormcheck/external/schoollogin"
	"dormcheck/utils"
	"errors"
	"fmt"
	"log"
	"strings"
)

// GetStudentActivityList 查询某个学号的可签到活动
func GetStudentActivityList(stuID string) ([]schoollogin.Activity, error) {
	// 查数据库获取 cookies
	student, err := database.GetStudentByStuID(stuID)
	if err != nil {
		return nil, fmt.Errorf("未找到学号信息: %v", err)
	}

	cookieStr := student.Cookies
	maxRefresh := sessionRefreshAttempts()
	for attempt := 0; ; attempt++ {
		if strings.TrimSpace(cookieStr) == "" {
			if attempt >= maxRefresh {
				return nil, errors.New("用户未登录或 Cookie 缺失")
			}
			refreshedCookies, _, refreshErr := RefreshStudentSession(stuID, "")
			if refreshErr != nil {
				return nil, fmt.Errorf("自动重新登录失败: %w", refreshErr)
			}
			cookieStr = utils.SerializeCookies(refreshedCookies)
		}

		cookies, err := utils.DeserializeCookies(cookieStr)
		if err != nil {
			return nil, fmt.Errorf("cookie 解析失败: %v", err)
		}

		// 发起请求
		activities, err := schoollogin.GetActivityList(cookies)
		if err == nil {
			return activities, nil
		}
		if errors.Is(err, schoollogin.ErrSessionExpired) && attempt < maxRefresh {
			log.Printf("🔄 学号 %s 登录状态已失效，正在自动重新登录并重试获取活动列表（第 %d 次）...", stuID, attempt+1)
			refreshedCookies, _, refreshErr := RefreshStudentSession(stuID, cookieStr)
			if refreshErr != nil {
				return nil, fmt.Errorf("获取活动失败: %v；自动重新登录失败: %v", err, refreshErr)
			}
			cookieStr = utils.SerializeCookies(refreshedCookies)
			continue
		}
		return nil, fmt.Errorf("获取活动失败: %v", err)
	}
}
