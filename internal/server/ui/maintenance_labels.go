package ui

import "fmt"

// FormatBytes formats a byte count into B / KB / MB / GB / TB with Pangu spacing.
func FormatBytes(b int64) string {
	if b < 0 {
		b = 0
	}
	const (
		kb = 1024.0
		mb = kb * 1024.0
		gb = mb * 1024.0
		tb = gb * 1024.0
	)
	fb := float64(b)
	switch {
	case fb < kb:
		return fmt.Sprintf("%d B", b)
	case fb < mb:
		return fmt.Sprintf("%.1f KB", fb/kb)
	case fb < gb:
		return fmt.Sprintf("%.1f MB", fb/mb)
	case fb < tb:
		return fmt.Sprintf("%.2f GB", fb/gb)
	default:
		return fmt.Sprintf("%.2f TB", fb/tb)
	}
}

// MaintTaskTypeLabel maps internal maintenance task_type enums to Chinese labels.
func MaintTaskTypeLabel(t string) string {
	switch t {
	case "verify":
		return "空间体检"
	case "cleanup":
		return "清理冗余"
	case "pack_cold":
		return "冷归档"
	case "rebuild_index":
		return "重建索引"
	default:
		return "存储维护"
	}
}

// MaintTaskStatusLabel maps internal maintenance task status enums to Chinese labels.
func MaintTaskStatusLabel(s string) string {
	switch s {
	case "queued":
		return "排队中"
	case "running":
		return "执行中"
	case "done":
		return "已完成"
	case "failed":
		return "失败"
	case "canceled":
		return "已取消"
	case "interrupted":
		return "已中断"
	default:
		return "未知"
	}
}

// MaintTaskStatusBadge maps maintenance task status enums to semantic badge classes.
func MaintTaskStatusBadge(s string) string {
	switch s {
	case "done":
		return "badge-ok"
	case "running":
		return "badge-accent"
	case "queued":
		return "badge-warn"
	case "failed", "interrupted":
		return "badge-danger"
	default:
		return ""
	}
}

// MaintHealthLabel maps verify health status enums to Chinese labels.
// Uses "健康" instead of "正常" to avoid visual confusion with account enabled status.
func MaintHealthLabel(h string) string {
	switch h {
	case "healthy":
		return "健康"
	case "attention":
		return "需关注"
	case "error":
		return "异常"
	default:
		return "未体检"
	}
}

// MaintHealthBadge maps verify health status enums to semantic badge classes.
func MaintHealthBadge(h string) string {
	switch h {
	case "healthy":
		return "badge-ok"
	case "attention":
		return "badge-warn"
	case "error":
		return "badge-danger"
	default:
		return ""
	}
}

// MaintIssueLabel maps verify issue codes to sanitized Chinese descriptions.
func MaintIssueLabel(code string) string {
	switch code {
	case "meta_db_missing":
		return "缺少元数据索引"
	case "symlink_detected":
		return "检测到异常符号链接"
	case "corrupt_cold_pack":
		return "冷归档包异常"
	case "corrupt_hot_meta":
		return "文章元数据损坏"
	case "missing_hot_file":
		return "归档正文缺失"
	case "missing_blob_ref":
		return "引用媒体缺失"
	case "corrupt_blob_hash":
		return "媒体哈希校验失败"
	case "unreferenced_blobs":
		return "可清理未引用媒体"
	case "stale_staging":
		return "过期临时缓存"
	default:
		return "存储待检查项"
	}
}
