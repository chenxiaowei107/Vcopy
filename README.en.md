# Vcopy 1.5.1

Vcopy is a portable folder copy and comparison tool by 小巍工作室 for Kylin Linux (amd64 and arm64) and Windows 10 (64-bit and 32-bit). The browser interface is in Chinese.

[Download v1.5.1](https://gitee.com/vicent107/Vcopy/releases/tag/v1.5.1) · [Release notes in Chinese](docs/v1.5.1.md) · [Chinese guide](README.md)

- For copies between drives, choose Auto (自动) to adjust concurrency when replacing many small files. Version 1.5 also speeds up paging in large folders and reuses buffers during copying and verification.
- Choose files, apply filters, save tasks and resume by scanning for completed files. Restoring a task never starts a copy automatically.
- By default, only older destination files are replaced. Other options keep both versions, skip existing files or allow replacement with confirmation.
- New files are created exclusively and written directly. Replacements use unique temporary files. Linux batches writeback for new files.
- Compare by size and modification time or by content. Newer destination files are initially unselected. Changed paths or incomplete scans require a fresh comparison.
- Verify copied content and export a CSV report with the actual destination paths. After an abrupt power loss, run an exact comparison before relying on the copy.

Build with Go 1.22 or later using `./build.sh`. Run `go test -race ./...` to test and `go test -run '^$' -bench BenchmarkStorage -benchmem` for storage benchmarks.

Licensed under [GPL-3.0](LICENSE).
