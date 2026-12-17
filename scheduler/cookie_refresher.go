package scheduler

import (
	"dormcheck/config"
	"dormcheck/database"
	"dormcheck/logic/student"
	"log"
	"sync"
	"time"
)

// StartCookieRefresher refreshes each unique student account once daily at the configured time.
func StartCookieRefresher() {
	go refreshStudentCookies()
	startConfiguredDailyJob("cookie_refresh_time", "18:00", false, refreshStudentCookies)
}

var refreshMu sync.Mutex

func refreshStudentCookies() {
	if !refreshMu.TryLock() {
		return
	}
	defer refreshMu.Unlock()
	log.Println("🔄 正在刷新所有学生 cookies...")

	var students []database.Student
	now := time.Now()
	dayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	if err := database.DB.Where("stu_id IN (SELECT stu_id FROM user_students) AND last_login < ?", dayStart).Find(&students).Error; err != nil {
		log.Printf("❌ 查询学生失败: %v", err)
		return
	}

	if len(students) == 0 {
		return
	}
	workers := config.GetInt("cookie_refresh_concurrency", 3)
	if workers < 1 {
		workers = 1
	}
	if workers > 20 {
		workers = 20
	}
	jobs := make(chan database.Student)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for stu := range jobs {
				refreshOneStudent(stu)
			}
		}()
	}
	interval := time.Hour / time.Duration(len(students))
	for i, stu := range students {
		jobs <- stu
		if i < len(students)-1 {
			time.Sleep(interval)
		}
	}
	close(jobs)
	wg.Wait()
	log.Println("✅ 所有学生 cookies 刷新完成")
}

func refreshOneStudent(stu database.Student) {
	refreshed, err := student.RefreshStudentSessionFromSnapshot(stu)
	if err != nil {
		log.Printf("⚠️ 登录失败: 学号=%s，错误=%s", stu.StuID, err.Error())
		return
	}
	if !refreshed {
		log.Printf("跳过过期的 cookies 刷新结果: 学号=%s", stu.StuID)
	}
}

// Lock tasks only after a continuous seven-day credential failure.
func StartInvalidAccountTaskDisabler() {
	go func() {
		disableExpiredInvalidAccountTasks()
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for range ticker.C {
			disableExpiredInvalidAccountTasks()
		}
	}()
}

func disableExpiredInvalidAccountTasks() {
	cutoff := time.Now().Add(-7 * 24 * time.Hour)
	var students []database.Student
	if err := database.DB.Where("auth_status = ? AND auth_failed_at IS NOT NULL AND auth_failed_at <= ?", "invalid", cutoff).Find(&students).Error; err != nil {
		log.Printf("查询超期失效账号失败: %v", err)
		return
	}
	for _, stu := range students {
		result := database.DB.Model(&database.Student{}).
			Where("stu_id = ? AND auth_status = ? AND auth_failed_at <= ?", stu.StuID, "invalid", cutoff).
			Update("auth_status", "locked")
		if result.Error != nil {
			log.Printf("锁定连续失效学生账号失败: %s: %v", stu.StuID, result.Error)
			continue
		}
		if result.RowsAffected == 0 {
			continue
		}
		student.LockTasksForInvalidStudent(stu.StuID)
	}
}
