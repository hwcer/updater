package updater

import "sync/atomic"

var (
	writeSequence  atomic.Uint64
	residualQueues atomic.Int64
)

// WriteSequence 进程内写入序号。仅用于判断核对结果是否过期，跨进程不能比较。
func WriteSequence() uint64 { return writeSequence.Load() }

// MarkWrite 非 updater 写入方在尝试提交前调用。失败、重试都使旧核对结果失效。
func MarkWrite() { writeSequence.Add(1) }

// ResidualQueues 返回所有数据域仍保留的失败批次数。同一队列重试多次只占一份。
func ResidualQueues() int64 { return residualQueues.Load() }

// 每个共享队列和独立挂载队列各有一位，随所属 Updater 串行访问。
type retryState bool

func (r *retryState) set(pending bool) {
	if bool(*r) == pending {
		return
	}
	*r = retryState(pending)
	if pending {
		residualQueues.Add(1)
	} else {
		residualQueues.Add(-1)
	}
}

// submit 同时处理首次提交和残留重试。队列保留与否以错误分级和批写裁决后的内容为准。
func (r *retryState) submit(u *Updater, queue *BulkWrite) error {
	b := *queue
	if b == nil {
		return nil
	}
	var err error
	if !u.status.Has(StatusTesting) {
		MarkWrite()
		err = b.Submit()
		if err == nil {
			onSubmitResult(nil)
		} else if onBulkWriteError(u, err) {
			// 逐条裁决后可能已无失败项。只修正统计，仍由原有重试流程清理实例。
			sized, ok := b.(interface{ Size() int })
			r.set(!ok || sized.Size() > 0)
			return err
		}
	}
	*queue = nil
	r.set(false)
	return err
}
