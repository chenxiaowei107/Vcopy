package main

import (
	"encoding/csv"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

type reportRecord struct {
	src, dst             string
	size                 int64
	status, verification string
}

// 任务结束后只保留报告所需字段，重试用的原任务由失败项单独保留。
func (j *Job) collectReport() {
	if len(j.records) == 0 {
		j.records = make([]reportRecord, 0, len(j.report))
	}
	for _, t := range j.report {
		r := reportRecord{t.rel, t.targetRel(), t.size, "未完成", "未核对"}
		switch {
		case t.bad.Load():
			r.status = "未确认落盘"
		case t.committed:
			r.status = "已拷贝"
		case t.skipReason != "":
			r.status = t.skipReason
		case t.skipped:
			r.status = "跳过已有文件"
		}
		if t.verified {
			r.verification = "核对一致"
		} else if t.verifyFailed {
			r.verification = "核对失败"
		}
		j.records = append(j.records, r)
	}
	j.report = nil
}

func handleExport(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	typ := q.Get("type")
	name := map[string]string{"failed": "未成功的文件", "diff": "对比结果", "report": "拷贝核对报告"}[typ]
	if name == "" {
		writeErr(w, "没有这样的清单")
		return
	}
	j, d := mgr.Current(), mgr.Diff()
	if typ == "diff" {
		if d == nil || int64(qInt(r, "diffId", 0)) != d.ID {
			writeErr(w, errStale.Error())
			return
		}
	} else if j == nil || int64(qInt(r, "jobId", 0)) != j.ID {
		writeErr(w, "任务已变化，请刷新")
		return
	}
	if typ == "report" {
		j.mu.Lock()
		ready := j.finished && j.Kind != "compare"
		j.mu.Unlock()
		if !ready {
			writeErr(w, "请在拷贝结束后导出")
			return
		}
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", "attachment; filename*=UTF-8''"+url.PathEscape(name+"-"+time.Now().Format("20060102-150405")+".csv"))
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write([]byte("\uFEFF"))
	cw := csv.NewWriter(w)
	defer cw.Flush()
	row := func(v ...string) bool {
		for i := range v {
			v[i] = csvSafe(v[i])
		}
		return cw.Write(v) == nil
	}
	ts := func(ms int64) string {
		if ms == 0 {
			return ""
		}
		return time.UnixMilli(ms).Format("2006-01-02 15:04:05")
	}
	number := func(n int64) string { return strconv.FormatInt(n, 10) }
	const chunk = 256
	switch typ {
	case "failed":
		row("文件", "原因")
		j.mu.Lock()
		n := len(j.failed)
		j.mu.Unlock()
		for i := 0; i < n; i += chunk {
			j.mu.Lock()
			group := append([]FailedItem(nil), j.failed[i:min(i+chunk, n)]...)
			j.mu.Unlock()
			for _, f := range group {
				if !row(f.Rel, f.Reason) {
					return
				}
			}
		}
	case "diff":
		row("文件", "情况", "说明", "源文件大小", "目标文件大小", "源修改时间", "目标修改时间", "处理结果")
		// 锁内仅拷贝一小批，慢速下载不阻塞拷贝协程。
		buf := make([]DiffEntry, chunk)
		for i := 0; i < len(d.entries); i += chunk {
			n := min(chunk, len(d.entries)-i)
			d.mu.Lock()
			for k := 0; k < n; k++ {
				buf[k] = *d.entries[i+k]
			}
			d.mu.Unlock()
			for _, e := range buf[:n] {
				status := ""
				if e.Status == "copied" {
					status = "已拷贝"
				} else if e.Status == "failed" {
					status = "失败：" + e.StatusMsg
				}
				src, dst := number(e.SrcSize), number(e.DstSize)
				if e.Kind == "extra" {
					src = ""
				}
				if e.Kind == "new" {
					dst = ""
				}
				if !row(e.Rel, kindText[e.Kind], e.Reason, src, dst, ts(e.SrcTime), ts(e.DstTime), status) {
					return
				}
			}
		}
	case "report":
		row("源目录", "目标目录", "源文件", "目标文件", "大小（字节）", "处理结果", "内容核对", "说明")
		src, dst := displayPath(j.retry.srcRoot), displayPath(j.retry.dstRoot)
		reasons := map[string]string{}
		for _, f := range j.failed {
			reasons[f.Rel] = joinNonEmpty([]string{reasons[f.Rel], f.Reason}, "，")
		}
		for _, v := range j.records {
			rel := displayPath(v.src)
			status := v.status
			if reasons[rel] != "" && status == "未完成" {
				status = "失败"
			}
			if !row(src, dst, rel, displayPath(v.dst), number(v.size), status, v.verification, reasons[rel]) {
				return
			}
			delete(reasons, rel)
		}
		for _, f := range j.failed {
			if reason, ok := reasons[f.Rel]; ok {
				if !row(src, dst, f.Rel, "", "", "失败", "未核对", reason) {
					return
				}
				delete(reasons, f.Rel)
			}
		}
		if len(j.records) == 0 && len(j.failed) == 0 {
			row(src, dst, "", "", "", j.result, "", j.message)
		}
	}
}
