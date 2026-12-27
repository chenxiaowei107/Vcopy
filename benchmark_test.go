package main

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// VCOPY_BENCH_SRC 和 VCOPY_BENCH_DST 可分别指向本机、移动盘或共享盘现有目录。
// 仅在独占临时目录下生成及删除基准数据。环境变量为空时使用系统临时目录。
func benchDir(b *testing.B, key string) string {
	b.Helper()
	dir, err := os.MkdirTemp(os.Getenv(key), "vcopy-bench-*")
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			b.Error(err)
		}
	})
	return dir
}

// 覆盖旧文件需要先同步临时文件。每一轮都重新准备旧版本，不把准备时间算进拷贝。
func BenchmarkSmallOverwrite(b *testing.B) {
	const count, size = 384, 4096
	src := benchDir(b, "VCOPY_BENCH_SRC")
	dst := benchDir(b, "VCOPY_BENCH_DST")
	opt := CopyOptions{Src: src, Dst: dst, Into: true, FilterJunk: true, SkipExisting: true, Conflict: "newer", Verify: true}
	stamp := time.Unix(1700010000, 0)
	prepare := func(root string, mt time.Time, tag byte) {
		b.Helper()
		data := make([]byte, size)
		for i := 0; i < count; i++ {
			data[0], data[1], data[2] = tag, byte(i), byte(i>>8)
			path := filepath.Join(root, fmt.Sprintf("F%06d.bin", i))
			if err := os.WriteFile(path, data, 0644); err != nil {
				b.Fatal(err)
			}
			if err := os.Chtimes(path, mt, mt); err != nil {
				b.Fatal(err)
			}
		}
		if err := syncFS(root); err != nil {
			b.Fatal(err)
		}
	}
	prepare(src, stamp, 1)
	b.SetBytes(count * size)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		prepare(dst, stamp.Add(-time.Hour), 0)
		for k := 0; k < count; k++ {
			f, err := os.Open(filepath.Join(src, fmt.Sprintf("F%06d.bin", k)))
			if err != nil {
				b.Fatal(err)
			}
			dropCache(f, 0, 0)
			f.Close()
		}
		b.StartTimer()
		j, err := mgr.Start("copy", func(j *Job) { runCopyJob(j, opt) })
		if err != nil {
			b.Fatal(err)
		}
		<-j.done
		if j.result != "success" || j.copiedFiles.Load() != count || j.verifiedFiles.Load() != count {
			b.Fatal(j.message)
		}
	}
}

func BenchmarkStorage(b *testing.B) {
	for _, tc := range []struct {
		name    string
		n, size int
	}{{"Small", 1000, 4096}, {"Large", 1, 64 << 20}} {
		b.Run(tc.name, func(b *testing.B) {
			src := benchDir(b, "VCOPY_BENCH_SRC")
			root := benchDir(b, "VCOPY_BENCH_DST")
			b.Logf("source %s, target %s", getFsInfo(src).FsType, getFsInfo(root).FsType)
			data := make([]byte, tc.size)
			for i := range data {
				data[i] = byte((i * 17) ^ (i >> 8))
			}
			for i := 0; i < tc.n; i++ {
				if e := os.WriteFile(filepath.Join(src, fmt.Sprintf("File%d.bin", i)), data, 0600); e != nil {
					b.Fatal(e)
				}
			}
			for _, verify := range []bool{false, true} {
				b.Run(fmt.Sprintf("Verify%v", verify), func(b *testing.B) {
					b.SetBytes(int64(tc.size * tc.n))
					for i := 0; i < b.N; i++ {
						dst := filepath.Join(root, "out")
						j, e := mgr.Start("copy", func(j *Job) { runCopyJob(j, CopyOptions{Src: src, Dst: dst, Into: true, Verify: verify}) })
						if e != nil {
							b.Fatal(e)
						}
						<-j.done
						if j.result != "success" || int(j.copiedFiles.Load()) != tc.n {
							b.Fatal(j.message)
						}
						b.StopTimer()
						if e = os.RemoveAll(dst); e != nil {
							b.Fatal(e)
						}
						b.StartTimer()
					}
				})
			}
		})
	}
}

// 单独测首屏和缓存命中，避免平均值掩盖大目录翻页时重复排序的问题。
func BenchmarkLargePicker(b *testing.B) {
	root := benchDir(b, "VCOPY_BENCH_SRC")
	const count = 100001
	for i := 0; i < count; i++ {
		if err := os.WriteFile(filepath.Join(root, fmt.Sprintf("File%d.txt", i)), nil, 0600); err != nil {
			b.Fatal(err)
		}
	}
	for _, offset := range []int{0, 200} {
		b.Run(fmt.Sprintf("Offset%d", offset), func(b *testing.B) {
			if offset != 0 {
				if _, err := listPickLevel(root, "", 0, 200); err != nil {
					b.Fatal(err)
				}
			}
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				level, err := listPickLevel(root, "", offset, 200)
				if err != nil || level.FilesTotal != count || len(level.Files) != 200 {
					b.Fatal("incomplete page", err)
				}
			}
		})
	}
}

func BenchmarkPicker(b *testing.B) {
	root := benchDir(b, "VCOPY_BENCH_SRC")
	for i := 0; i < 10000; i++ {
		if err := os.WriteFile(filepath.Join(root, fmt.Sprintf("File%d.txt", i)), nil, 0600); err != nil {
			b.Fatal(err)
		}
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := listPickLevel(root, "", i%50*200, 200); err != nil {
			b.Fatal(err)
		}
	}
}
