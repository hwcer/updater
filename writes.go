package updater

import (
	"fmt"
	"runtime/debug"
	"sync/atomic"

	"github.com/hwcer/logger"
)

// residualQueues 全局残留批次数。同一队列重试多次只占一份——它是「还有多少
// 批欠着没落库」的进程级事实,停服核对(F9)据此判定能否 READY。
var residualQueues atomic.Int64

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
		err = b.Submit()
		if err == nil {
			onSubmitResult(nil)
		} else if onBulkWriteError(u, err) {
			// 逐条处理后已经清空的批次仍返回本次错误，但不再保留空队列。
			sized, ok := b.(interface{ Size() int })
			if !ok || sized.Size() > 0 {
				r.set(true)
				return err
			}
		}
	}
	*queue = nil
	r.set(false)
	return err
}

// HasResidual 是否持有待重试的残留批次(共享队列或任一挂载独立队列)。
// 停服准备的主动清欠账(yyds players.Flusher.Settle)据此挑选对象。
func (u *Updater) HasResidual() bool {
	if u.retry {
		return true
	}
	for _, h := range u.Mounts.tables {
		if h.retry {
			return true
		}
	}
	return false
}

// flushResidual 在开始新请求、重载或卸载前单独提交上一轮的残留队列(共享 bulkWrite
// + 各挂载表独立队列——2026-12-22 补盲区:Mounts 残留原先无统一清偿点)。
//
// 任一批次失败就停止:旧写入未落地前不能读回旧值或追加新数据(跨轮同文档同字段的
// 新旧 $set 在无序批里终值不定,guild entity flush 2026-09-24 定案,F2 推广)。
// 测试模式(StatusTesting)只改内存不写库,队列在 retryState.submit 内一并丢弃。
func (u *Updater) flushResidual() (err error) {
	// 转正前重试写入时，panic 也按提交失败返回，保留原队列供下次重试。
	defer func() {
		if e := recover(); e != nil {
			err = fmt.Errorf("flushResidual panic: %v", e)
			logger.Alert("%v\n%s", err, debug.Stack())
		}
	}()
	if err = u.retry.submit(u, &u.bulkWrite); err != nil {
		return err
	}
	for _, h := range u.Mounts.tables {
		if err = h.retry.submit(u, &h.bulk); err != nil {
			return err
		}
	}
	return nil
}
