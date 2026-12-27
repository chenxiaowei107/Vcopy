package main

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Pauser 基于通道的暂停控制，取消任务时能立即唤醒等待者
type Pauser struct {
	mu sync.Mutex
	ch chan struct{} // 非 nil 表示已暂停；继续时关闭
}

func (p *Pauser) Pause() {
	p.mu.Lock()
	if p.ch == nil {
		p.ch = make(chan struct{})
	}
	p.mu.Unlock()
}

func (p *Pauser) Resume() {
	p.mu.Lock()
	if p.ch != nil {
		close(p.ch)
		p.ch = nil
	}
	p.mu.Unlock()
}

func (p *Pauser) Paused() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.ch != nil
}

func (p *Pauser) Wait(ctx context.Context) error {
	p.mu.Lock()
	ch := p.ch
	p.mu.Unlock()
	if ch != nil {
		select {
		case <-ch:
		case <-ctx.Done():
		}
	}
	return ctx.Err()
}

// FailedItem 失败记录。task 非空表示可以“重试失败项”
type FailedItem struct {
	Rel    string `json:"rel"`
	Reason string `json:"reason"`
	task   *fileTask
}

// retryContext 记录重试失败项所需的上下文
type retryContext struct {
	srcRoot, dstRoot string
	workers          int
	verify           bool
	diffID           int64
}

// Job 一次任务（拷贝 / 对比 / 按对比结果拷贝 / 重试）
type Job struct {
	records []reportRecord
	ID      int64
	Kind    string
	ctx     context.Context
	stop    context.CancelFunc
	done    chan struct{}
	pause   Pauser

	mu           sync.Mutex
	phase        string
	message      string
	result       string // success / warning / error / cancelled
	finished     bool
	failed       []FailedItem
	retryCount   int
	report       []*fileTask
	protected    atomic.Int64
	writtenFiles atomic.Int64
	retry        retryContext
	started      time.Time
	ended        time.Time

	failedVer     atomic.Int64
	indeterminate atomic.Bool
	current       atomic.Pointer[string]

	// 当前阶段进度
	pTotalBytes atomic.Int64
	pDoneBytes  atomic.Int64
	pTotalFiles atomic.Int64
	pDoneFiles  atomic.Int64

	// 汇总
	copiedFiles   atomic.Int64
	copiedBytes   atomic.Int64
	skippedFiles  atomic.Int64
	skippedBytes  atomic.Int64
	verifiedFiles atomic.Int64
	skippedLinks  atomic.Int64
	tzShifted     atomic.Int64 // 修改时间正好差整小时、按相同处理的文件数（FAT 时区差异）
	copyNanos     atomic.Int64 // 纯拷贝阶段耗时（用于平均速度）

	// 速度（仅由 Manager.tick 在 tickMu 下访问）
	lastDone  int64
	lastTick  time.Time
	lastPhase string
	speed     float64
}

func (j *Job) setPhase(phase, msg string, indeterminate bool) {
	j.mu.Lock()
	j.phase = phase
	j.message = msg
	j.mu.Unlock()
	j.indeterminate.Store(indeterminate)
	j.pTotalBytes.Store(0)
	j.pDoneBytes.Store(0)
	j.pTotalFiles.Store(0)
	j.pDoneFiles.Store(0)
	j.setCurrent("")
}

func (j *Job) setMessage(msg string) {
	j.mu.Lock()
	j.message = msg
	j.mu.Unlock()
}

func (j *Job) setCurrent(rel string) { j.current.Store(&rel) }

func (j *Job) finish(result, msg string) {
	j.mu.Lock()
	j.collectReport()
	j.finished = true
	j.result = result
	j.message = msg
	j.phase = "done"
	j.ended = time.Now()
	j.mu.Unlock()
	j.indeterminate.Store(false)
	j.setCurrent("")
}

func (j *Job) addFailure(rel, reason string, t *fileTask) {
	j.mu.Lock()
	if t != nil {
		j.retryCount++
	}
	j.failed = append(j.failed, FailedItem{Rel: displayPath(rel), Reason: reason, task: t})
	j.mu.Unlock()
	j.failedVer.Add(1)
}

func (j *Job) failedCount() int {
	j.mu.Lock()
	defer j.mu.Unlock()
	return len(j.failed)
}

func (j *Job) cancelled() bool { return j.ctx.Err() != nil }

// Manager 全局只保留一个当前任务；启动新任务时先停止旧任务并等待其完全退出
type Manager struct {
	mu     sync.Mutex
	cur    *Job
	diff   *DiffResult
	nextID int64
	snap   atomic.Pointer[Snapshot]
	seq    atomic.Int64
	tickMu sync.Mutex // tick 由定时器和接口同时调用，速度计算的字段要串行访问
}

var mgr = newManager()

func newManager() *Manager {
	m := &Manager{}
	m.snap.Store(&Snapshot{Phase: "idle", Message: "就绪"})
	go m.ticker()
	return m
}

func (m *Manager) Current() *Job {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cur
}

func (m *Manager) Running() bool {
	j := m.Current()
	if j == nil {
		return false
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	return !j.finished
}

func (m *Manager) Diff() *DiffResult {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.diff
}

func (m *Manager) setDiff(d *DiffResult) {
	m.mu.Lock()
	m.diff = d
	m.mu.Unlock()
}

// Start 启动新任务。返回错误表示已有任务在执行（需先取消）
func (m *Manager) Start(kind string, run func(j *Job)) (*Job, error) {
	return m.startChecked(kind, run, nil)
}
func (m *Manager) startChecked(kind string, run func(*Job), check func(*Job, *DiffResult) bool) (*Job, error) {
	m.mu.Lock()
	prev := m.cur
	if prev != nil {
		prev.mu.Lock()
		busy := !prev.finished
		prev.mu.Unlock()
		if busy {
			m.mu.Unlock()
			return nil, fmt.Errorf("已有任务正在执行，请先取消或等待完成")
		}
	}
	if check != nil && !check(prev, m.diff) {
		m.mu.Unlock()
		return nil, errStale
	}
	m.nextID++
	ctx, cancel := context.WithCancel(context.Background())
	j := &Job{ID: m.nextID, Kind: kind, ctx: ctx, stop: cancel, done: make(chan struct{}), started: time.Now()}
	j.phase = "starting"
	j.message = "正在准备…"
	if kind == "compare" || kind == "copy" {
		m.diff = nil
	}
	m.cur = j
	m.mu.Unlock()

	go func() {
		defer close(j.done)
		defer cancel()
		// 上一个任务已 finished，但其协程可能仍在收尾（清理临时文件），等它彻底退出
		if prev != nil {
			<-prev.done
		}
		defer func() {
			if r := recover(); r != nil {
				j.finish("error", fmt.Sprintf("内部错误：%v", r))
			}
		}()
		run(j)
		j.mu.Lock()
		fin := j.finished
		j.mu.Unlock()
		if !fin {
			j.finish("success", "完成")
		}
	}()
	return j, nil
}

// Cancel 取消当前任务（立即返回）
func (m *Manager) Cancel() {
	if j := m.Current(); j != nil {
		j.stop()
		j.pause.Resume()
	}
}

// CancelAndWait 取消并等待当前任务退出（用于程序退出时清理临时文件）
func (m *Manager) CancelAndWait(timeout time.Duration) {
	j := m.Current()
	if j == nil {
		return
	}
	j.stop()
	j.pause.Resume()
	select {
	case <-j.done:
	case <-time.After(timeout):
	}
}

// ---------- 实时快照 ----------

type Snapshot struct {
	Seq           int64     `json:"seq"`
	JobID         int64     `json:"jobId"`
	Kind          string    `json:"kind"`
	Phase         string    `json:"phase"`
	Message       string    `json:"message"`
	Result        string    `json:"result"`
	Running       bool      `json:"running"`
	Paused        bool      `json:"paused"`
	Indeterminate bool      `json:"indeterminate"`
	TotalBytes    int64     `json:"totalBytes"`
	DoneBytes     int64     `json:"doneBytes"`
	TotalFiles    int64     `json:"totalFiles"`
	DoneFiles     int64     `json:"doneFiles"`
	Speed         float64   `json:"speed"`
	Eta           float64   `json:"eta"`
	Elapsed       float64   `json:"elapsed"`
	Current       string    `json:"current"`
	WrittenFiles  int64     `json:"writtenFiles"`
	Protected     int64     `json:"protected"`
	CopiedFiles   int64     `json:"copiedFiles"`
	CopiedBytes   int64     `json:"copiedBytes"`
	SkippedFiles  int64     `json:"skippedFiles"`
	SkippedBytes  int64     `json:"skippedBytes"`
	VerifiedFiles int64     `json:"verifiedFiles"`
	SkippedLinks  int64     `json:"skippedLinks"`
	CopySeconds   float64   `json:"copySeconds"`
	FailedCount   int       `json:"failedCount"`
	FailedVer     int64     `json:"failedVer"`
	Retryable     int       `json:"retryable"`
	Diff          *DiffMeta `json:"diff"`
}

func (m *Manager) ticker() {
	t := time.NewTicker(500 * time.Millisecond)
	defer t.Stop()
	for range t.C {
		m.tick()
	}
}

func (m *Manager) tick() {
	m.tickMu.Lock()
	defer m.tickMu.Unlock()
	m.mu.Lock()
	j := m.cur
	d := m.diff
	m.mu.Unlock()

	s := &Snapshot{Phase: "idle", Message: "就绪"}
	if j != nil {
		now := time.Now()
		j.mu.Lock()
		s.JobID, s.Kind, s.Phase, s.Message, s.Result = j.ID, j.Kind, j.phase, j.message, j.result
		s.Running = !j.finished
		s.FailedCount = len(j.failed)
		s.Retryable = j.retryCount
		end := j.ended
		if !j.finished {
			end = now
		}
		s.Elapsed = end.Sub(j.started).Seconds()
		j.mu.Unlock()

		s.Paused = s.Running && j.pause.Paused()
		s.Indeterminate = j.indeterminate.Load()
		s.TotalBytes, s.DoneBytes = j.pTotalBytes.Load(), j.pDoneBytes.Load()
		s.TotalFiles, s.DoneFiles = j.pTotalFiles.Load(), j.pDoneFiles.Load()
		if c := j.current.Load(); c != nil {
			s.Current = displayPath(*c)
		}
		s.WrittenFiles, s.Protected = j.writtenFiles.Load(), j.protected.Load()
		s.CopiedFiles, s.CopiedBytes = j.copiedFiles.Load(), j.copiedBytes.Load()
		s.SkippedFiles, s.SkippedBytes = j.skippedFiles.Load(), j.skippedBytes.Load()
		s.VerifiedFiles = j.verifiedFiles.Load()
		s.SkippedLinks = j.skippedLinks.Load()
		s.CopySeconds = time.Duration(j.copyNanos.Load()).Seconds()
		s.FailedVer = j.failedVer.Load()

		// 平滑速度：指数移动平均，阶段切换或暂停时清零
		if !s.Running || s.Paused || j.lastPhase != s.Phase || j.lastTick.IsZero() || s.DoneBytes < j.lastDone {
			j.speed = 0
		} else if dt := now.Sub(j.lastTick).Seconds(); dt > 0 {
			inst := float64(s.DoneBytes-j.lastDone) / dt
			if j.speed == 0 {
				j.speed = inst
			} else {
				j.speed = 0.3*inst + 0.7*j.speed
			}
		}
		j.lastDone, j.lastTick, j.lastPhase = s.DoneBytes, now, s.Phase
		s.Speed = j.speed
		if s.Speed > 0 && s.TotalBytes > s.DoneBytes {
			s.Eta = float64(s.TotalBytes-s.DoneBytes) / s.Speed
		}
	}
	if d != nil {
		s.Diff = d.Meta()
	}
	s.Seq = m.seq.Add(1)
	m.snap.Store(s)
}

// ---------- 工具 ----------

func formatSize(b int64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	units := []string{"KB", "MB", "GB", "TB", "PB"}
	v := float64(b) / unit
	i := 0
	for v >= unit && i < len(units)-1 {
		v /= unit
		i++
	}
	return fmt.Sprintf("%.2f %s", v, units[i])
}

func joinNonEmpty(parts []string, sep string) string {
	out := parts[:0:0]
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, sep)
}
