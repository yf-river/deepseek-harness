// 机器人的调度与运行状态。手动触发和每日定时走完全同一条执行路径，
// 区别只是谁触发的；两者共用一把互斥锁，保证同一时刻只有一个批次在跑。

package main

import (
	"strings"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"path/filepath"
	"sync"
	"time"

	"chainweaver-studio/robot"
)

// suiteTimeout 是单个主流程的等待上限，必须大于 client 的 RunTimeout（90 分钟），
// 让 client 先给出明确的「等待超时」结论，而不是让 context 先取消成含糊的「已取消」。
const suiteTimeout = 100 * time.Minute

// batchTimeout 是整批的上限。三个套件最坏情况各接近上限，给 6 小时足够，
// 作用只是防止批次永久挂住占着互斥锁。
const batchTimeout = 6 * time.Hour

// 机器人状态机的几个取值，供前端展示。
const (
	robotIdle    = "idle"
	robotRunning = "running"
)

// robotState 是一次运行的快照，也是 /api/robot 的返回体。
type robotState struct {
	Status string `json:"status"`
	// Trigger 说明这次是谁触发的：manual 或 schedule。
	Trigger   string `json:"trigger"`
	StartedAt string `json:"startedAt"`
	EndedAt   string `json:"endedAt"`
	// Verdict 是 PASS / FAILED / PARTIAL，跑完后才有值。
	Verdict string `json:"verdict"`
	// Subject 与 MailStatus 反映发信结果，发信失败不影响批次结果。
	Subject    string             `json:"subject"`
	MailStatus string             `json:"mailStatus"`
	MailError  string             `json:"mailError"`
	Results    []robot.RunSummary `json:"results"`
	// Message 是给人看的一句话，比如「正在执行 Mira 主流程」或错误说明。
	Message string `json:"message"`
	// LastError 记录执行器自身的异常。
	LastError string `json:"lastError"`
}

// firstNonEmpty 取第一个非空字符串，用于把两个可选的错误字段合成一个上报。
func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// robotRunner 持有配置与当前状态。
type robotRunner struct {
	config *RobotConfig
	client *robot.Client
	// runMu 保证同一时刻只有一个批次在跑。TryLock 失败直接拒绝，不排队：
	// 让用户知道「已经在跑了」，比默默排队更清楚。
	runMu   sync.Mutex
	stateMu sync.Mutex
	state   robotState
	// location 是定时触发用的时区。
	location *time.Location
	// scheduleChanged 在设置变更时唤醒调度循环重算触发时间。
	scheduleChanged chan struct{}
	// store 是运行记录的持久化层。为 nil 时退化为不存历史（仅测试场景）。
	store *store
}

// newRobotRunner 构造运行器。机器人未配置时返回 nil，调用方据此决定是否挂载路由。
func newRobotRunner(config *RobotConfig) (*robotRunner, error) {
	if config == nil {
		return nil, nil
	}
	if config.CWTURL == "" {
		return nil, fmt.Errorf("robot.cwt_url 不能为空")
	}
	location := time.Local
	if config.Timezone != "" {
		parsed, err := time.LoadLocation(config.Timezone)
		if err != nil {
			return nil, fmt.Errorf("robot.schedule_timezone 无效: %w", err)
		}
		location = parsed
	}
	if config.ArtifactDir == "" {
		config.ArtifactDir = "run/robot"
	}
	if config.MailBin == "" {
		config.MailBin = "wecom-cli"
	}
	// 运行记录统一落在 ArtifactDir 下的 SQLite 文件里，不再按批次建目录。
	dbPath := filepath.Join(config.ArtifactDir, "robot.db")
	recordStore, storeErr := openStore(dbPath)
	if storeErr != nil {
		log.Printf("打开运行记录数据库失败（历史将不可用）: %v", storeErr)
		recordStore = nil
	}

	return &robotRunner{
		config:   config,
		client:   robot.NewClient(config.CWTURL),
		store:    recordStore,
		location:        location,
		scheduleChanged: make(chan struct{}, 1),
		state:           robotState{Status: robotIdle, Message: "尚未执行过"},
	}, nil
}

// snapshot 返回当前状态的副本。
func (r *robotRunner) snapshot() robotState {
	r.stateMu.Lock()
	defer r.stateMu.Unlock()
	return r.state
}

// update 在锁内改状态，避免并发读写。
func (r *robotRunner) update(mutate func(*robotState)) robotState {
	r.stateMu.Lock()
	defer r.stateMu.Unlock()
	mutate(&r.state)
	return r.state
}

// Trigger 手动触发一次。已有批次在跑时返回 false，不排队。
func (r *robotRunner) Trigger() (bool, robotState) {
	if !r.runMu.TryLock() {
		return false, r.snapshot()
	}
	current := r.update(func(s *robotState) {
		*s = robotState{
			Status:    robotRunning,
			Trigger:   "manual",
			StartedAt: time.Now().In(cstZone()).Format(time.RFC3339),
			Message:   "正在提交主流程…",
		}
	})
	// 异步跑，接口立刻返回，前端轮询 /api/robot 看进度。
	go func() {
		defer r.runMu.Unlock()
		r.execute("manual")
	}()
	return true, current
}

// StartSchedule 启动调度循环。循环常驻：设置里 enabled 为 false 时只是不触发，
// 这样页面上随时开关都不用重启进程。
func (r *robotRunner) StartSchedule() {
	log.Printf("机器人调度已启动（enabled=%v, schedule=%q, tz=%s）",
		r.config.Enabled, r.config.Schedule, r.location)
	go func() {
		// lastFiredAt 记录本进程内上一次定时触发的时刻，用于防止同一时点重复触发。
		var lastFiredAt *time.Time
		for {
			settings := r.currentSettings()
			if !settings.Enabled {
				// 未启用时静默等待设置变更，不空转。
				select {
				case <-r.scheduleChanged:
				case <-time.After(30 * time.Second):
				}
				continue
			}
			hour, minute, err := parseSchedule(settings.Schedule)
			if err != nil {
				log.Printf("机器人 schedule 无效，等待修改: %v", err)
				<-r.scheduleChanged
				continue
			}

			// 防重复触发：如果今天这个时点已经跑过（同一个进程内），直接排到明天。
			// 配置变更或时钟抖动都可能让循环回到这里时仍处于同一分钟。
			next := nextOccurrence(time.Now().In(r.location), hour, minute)
			if lastFiredAt != nil && sameDay(lastFiredAt.In(r.location), next) &&
				lastFiredAt.Hour() == hour && lastFiredAt.Minute() == minute {
				next = next.AddDate(0, 0, 1)
			}
			timer := time.NewTimer(time.Until(next))
			select {
			case <-timer.C:
				// 到点触发。上一批还在跑就跳过本日，宁可漏一天也不并发抢占 CWT 环境。
				if !r.runMu.TryLock() {
					log.Printf("跳过本日定时巡检：上一批仍在执行")
					continue
				}
				r.update(func(s *robotState) {
					*s = robotState{
						Status:    robotRunning,
						Trigger:   "schedule",
						StartedAt: time.Now().In(cstZone()).Format(time.RFC3339),
						Message:   "正在提交主流程…",
					}
				})
				fired := time.Now()
				lastFiredAt = &fired
				r.execute("schedule")
				r.runMu.Unlock()
			case <-r.scheduleChanged:
				timer.Stop()
				log.Printf("机器人设置已变更，重算下一次触发时间")
			}
		}
	}()
}

// execute 是一次批次的完整流程：跑完所有 suite → 汇总 → 发信 → 落盘。
// 任何一步失败都写入状态，不 panic、不阻塞后续批次。
func (r *robotRunner) execute(trigger string) {
	defer func() {
		if recovered := recover(); recovered != nil {
			log.Printf("机器人执行异常: %v", recovered)
			r.update(func(s *robotState) {
				s.Status = robotIdle
				s.LastError = fmt.Sprintf("执行异常: %v", recovered)
				s.Message = "执行异常"
			})
		}
	}()

	startedAt := time.Now()

	// 开跑前确认没有在途任务，避免和别人的运行抢环境。查不到就当作有在途：
	// 「查不到」不能当成「没有」。
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	active, err := r.client.ActiveRuns(ctx)
	cancel()
	if err != nil {
		r.update(func(s *robotState) {
			s.Status = robotIdle
			s.LastError = "检查在途任务失败: " + err.Error()
			s.Message = "未能开始：无法确认在途任务"
		})
		return
	}
	if active > 0 {
		r.update(func(s *robotState) {
			s.Status = robotIdle
			s.LastError = fmt.Sprintf("当前有 %d 个在途任务", active)
			s.Message = "未能开始：CWT 上有在途任务"
		})
		return
	}

	// 到这里才生成批次号：前面任何一步提前返回都不该留下记录，
	// 否则历史里会出现"跑过但没结果"的条目。
	batch := robot.NewBatchID()

	names := make(map[string]string, len(r.config.Suites))
	for _, suite := range r.config.Suites {
		if suite.Name == "" {
			names[suite.ID] = suite.ID
			continue
		}
		names[suite.ID] = suite.Name
	}

	// 整批一个总 deadline，防止某个套件把互斥锁永久占住。
	batchCtx, batchCancel := context.WithTimeout(context.Background(), batchTimeout)
	defer batchCancel()

	results := make([]robot.RunSummary, 0, len(r.config.Suites))
	for _, suite := range r.config.Suites {
		if batchCtx.Err() != nil {
			results = append(results, robot.RunSummary{
				ID:     suite.ID,
				Suites: []string{suite.ID},
				Status: robot.StatusError,
				Error:  "跳过：整批已超过总时限",
			})
			continue
		}
		r.update(func(s *robotState) {
			s.Message = fmt.Sprintf("正在执行 %s…", names[suite.ID])
			s.Results = results
		})
		// 单个 suite 的 context 要比 client 的 RunTimeout 更长，否则 context 先到期，
		// 错误会变成含糊的 "已取消"，看不出到底是超时还是别的原因。
		// 从 batchCtx 派生：整批超时能真正打断当前套件，而不是等它自己跑完。
		suiteCtx, suiteCancel := context.WithTimeout(batchCtx, suiteTimeout)
		outcome := r.client.Run(suiteCtx, batch, []robot.Suite{suite})
		suiteCancel()
		results = append(results, outcome...)
		r.update(func(s *robotState) { s.Results = results })
	}

	endedAt := time.Now()
	verdict := robot.Verdict(results)
	subject := robot.Subject(verdict, endedAt)
	body := robot.RenderBody(results, names, startedAt, endedAt)

	mailer := robot.Mailer{Bin: r.config.MailBin, To: r.config.MailTo, DryRun: !r.config.SendMail}
	mailStatus := "已发送"
	var mailErr string
	if _, err := mailer.SendText(context.Background(), subject, body); err != nil {
		// 发信失败是独立结论，不能写成测试失败，也不能写成已送达。
		mailStatus = "发送失败"
		mailErr = err.Error()
		log.Printf("机器人发信失败: %v", err)
	} else if !r.config.SendMail {
		// 只在不发信模式下才出现，说明当前是故意不发，不是发送失败。
		mailStatus = "未发信（已关闭发信）"
	}

	final := r.update(func(s *robotState) {
		s.Status = robotIdle
		s.Trigger = trigger
		s.EndedAt = endedAt.In(cstZone()).Format(time.RFC3339)
		s.Verdict = verdict
		s.Subject = subject
		s.MailStatus = mailStatus
		s.MailError = mailErr
		s.Results = results
		s.Message = fmt.Sprintf("完成：%s，批次 %s", verdict, batch.ID)
	})

	// 批次记录与运行状态都入库。批次号唯一，重复写入按覆盖处理。
	if r.store != nil {
		entry := historyEntry{
			Dir:       batch.ID,
			Trigger:   final.Trigger,
			Verdict:   final.Verdict,
			StartedAt: final.StartedAt,
			EndedAt:   final.EndedAt,
			Subject:   final.Subject,
			MailState: final.MailStatus,
			Detail:    final.Results,
			// 发信失败和执行器异常是两件事，但都要留痕：
			// 原来只写 LastError，发信错误被丢掉，界面只能显示「发送失败」看不出原因。
			LastError: firstNonEmpty(final.LastError, final.MailError),
		}
		for _, result := range final.Results {
			switch result.Status {
			case robot.StatusPassed:
				entry.PassCount++
			case robot.StatusFailed:
				entry.FailCount++
			default:
				entry.Incomplete++
			}
			entry.Suites = append(entry.Suites, historySuite{
				ID:           result.ID,
				Status:       result.Status,
				DurationText: result.DurationText,
				Validated:    result.Validated,
				DetailURL:    result.DetailURL,
				Error:        result.Error,
				Failure:      result.Failure,
			})
		}
		if err := r.store.saveBatch(entry); err != nil {
			log.Printf("写入运行记录失败: %v", err)
		}
		if err := r.store.saveRobotState(final); err != nil {
			log.Printf("保存机器人状态失败: %v", err)
		}
		// 保留策略：只留最近 historyRetention 内的批次。
		// 原来目录方案没有清理机制，批次目录会无限增长；入库后顺手把过期记录删掉。
		if removed, pruneErr := r.store.pruneBefore(time.Now().Add(-historyRetention)); pruneErr != nil {
			log.Printf("清理过期运行记录失败: %v", pruneErr)
		} else if removed > 0 {
			log.Printf("已清理 %d 条过期运行记录（保留 %s）", removed, historyRetention)
		}
	}
	log.Printf("机器人批次完成：%s，批次 %s", verdict, batch.ID)
}

// historyRetention 是运行记录的保留时长。
// 一年按每天一次算是 365 条，占用很小；过久的记录对排查也没意义。
const historyRetention = 365 * 24 * time.Hour

// catchUpMissedRun 在启动时补跑当天漏掉的批次。
//
// 为什么需要：进程重启会杀掉正在执行的批次，而定时器只认"下一次触发"，
// 不会回头补当天已过的时间点。没有这个逻辑，每次在触发时间之后部署都会静默漏一天。
// 判据只看"今天有没有成功产生过批次"，不判断批次成败——跑失败也算跑过，
// 不重复打扰。
func (r *robotRunner) catchUpMissedRun() {
	settings := r.currentSettings()
	if !settings.Enabled {
		return
	}
	hour, minute, err := parseSchedule(settings.Schedule)
	if err != nil {
		return
	}
	now := time.Now().In(r.location)
	// 还没到今天这个时点，交给正常定时器。
	scheduled := time.Date(now.Year(), now.Month(), now.Day(), hour, minute, 0, 0, r.location)
	if now.Before(scheduled) {
		return
	}
	// 今天已有批次（哪怕失败）就不再补。
	history := r.loadHistory(0)
	for _, item := range history {
		stamp := item.EndedAt
		if stamp == "" {
			stamp = item.StartedAt
		}
		parsed, parseErr := time.Parse(time.RFC3339, stamp)
		if parseErr != nil {
			continue
		}
		if sameDay(parsed.In(r.location), now) {
			return
		}
	}
	log.Printf("补跑当天漏掉的定时巡检（%02d:%02d 已过且今天没有批次）", hour, minute)
	if !r.runMu.TryLock() {
		return
	}
	r.update(func(s *robotState) {
		*s = robotState{
			Status:    robotRunning,
			Trigger:   "catchup",
			StartedAt: time.Now().In(cstZone()).Format(time.RFC3339),
			Message:   "补跑当天漏掉的巡检…",
		}
	})
	go func() {
		defer r.runMu.Unlock()
		r.execute("catchup")
	}()
}

// restoreLastState 从最近一个批次目录恢复上次结果，让服务重启后仍能回答
// 「昨晚跑得怎么样」。找不到就保持初始状态，不报错。
func (r *robotRunner) restoreLastState() {
	if r.store == nil {
		return
	}
	state, ok := r.store.loadRobotState()
	if !ok {
		return
	}
	// 老记录的 durationText 可能为空，用原始 duration 补出来。
	for index := range state.Results {
		if state.Results[index].DurationText == "" && state.Results[index].Duration != "" {
			state.Results[index].DurationText = robot.FormatDuration(state.Results[index].Duration)
		}
	}
	// 恢复出来的状态一律置为 idle：进程重启过，不可能还有批次在跑。
	state.Status = robotIdle
	state.Message = fmt.Sprintf("上次结果：%s，批次 %s", state.Verdict, state.StartedAt)
	r.update(func(s *robotState) { *s = state })
	log.Printf("已恢复上次巡检结果：%s", state.Verdict)
}

// cstZone 返回北京时区，用于状态里的时间展示。
func cstZone() *time.Location { return time.FixedZone("CST", 8*3600) }

// parseSchedule 解析 HH:MM。
func parseSchedule(raw string) (int, int, error) {
	var hour, minute int
	if _, err := fmt.Sscanf(raw, "%d:%d", &hour, &minute); err != nil {
		return 0, 0, fmt.Errorf("schedule 需为 HH:MM，收到 %q", raw)
	}
	if hour < 0 || hour > 23 || minute < 0 || minute > 59 {
		return 0, 0, fmt.Errorf("schedule 超出范围: %q", raw)
	}
	return hour, minute, nil
}

// nextOccurrence 返回 now 之后的下一个 hour:minute。
func nextOccurrence(now time.Time, hour, minute int) time.Time {
	next := time.Date(now.Year(), now.Month(), now.Day(), hour, minute, 0, 0, now.Location())
	if !next.After(now) {
		next = next.AddDate(0, 0, 1)
	}
	return next
}

// sameDay 判断两个时刻是否是同一公历日（按给定时区）。
func sameDay(a, b time.Time) bool {
	ay, am, ad := a.Date()
	by, bm, bd := b.Date()
	return ay == by && am == bm && ad == bd
}

func mustJSON(payload any) []byte {
	encoded, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return []byte("{}")
	}
	return encoded
}
