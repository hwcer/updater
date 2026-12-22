package updater

import "testing"

// 残留队列计数(F9 就绪判定的数据源)与 F2 修订后的清偿语义:
// 残留未清时 Reset 拒绝访问、清偿路径不再产生第二次残留。

func TestWriteAccounting(t *testing.T) {
	base := ResidualQueues()
	bw := &bwRetryBulk{failN: 2}
	u := newBWRetryUpdater(t, bw, &bwValuesModel{data: map[int32]int64{}})
	u.Reset()
	u.Add(100, 1)
	if _, err := u.Submit(); err == nil {
		t.Fatal("首次提交应失败")
	}
	u.Release()
	if ResidualQueues() != base+1 {
		t.Fatal("首次失败应登记一个残留队列")
	}
	if err := u.Reset(); err == nil {
		t.Fatal("重试失败应拒绝本次请求")
	}
	u.Release()
	if ResidualQueues() != base+1 {
		t.Fatal("重试失败不产生第二份残留")
	}
	if err := u.Unload(); err != nil {
		t.Fatal(err)
	}
	// Values.unload 会再构造一个尾批，残留和尾批各调用一次 Submit。
	if ResidualQueues() != base || bw.submits != 4 {
		t.Fatalf("卸载后残留 %d，提交 %d 次", ResidualQueues()-base, bw.submits)
	}
}

type settledBulk struct{ bwRetryBulk }

func (*settledBulk) Size() int { return 0 }

func TestWriteAccountingDiscard(t *testing.T) {
	base := ResidualQueues()
	u := newBWRetryUpdater(t, &bwRetryBulk{}, &bwValuesModel{data: map[int32]int64{}})
	u.bulkWrite = &settledBulk{bwRetryBulk{failN: 1}}
	if err := u.Reset(); err == nil || u.bulkWrite != nil || ResidualQueues() != base {
		t.Fatal("已逐条裁决的空批次必须回错，但不计入待重试数量")
	}
	u.Release()
	if err := u.Reset(); err != nil {
		t.Fatal("空批次已清,下次请求应放行")
	}
	u.Release()
	u.bulkWrite = &bwRetryBulk{failN: -1}
	if err := u.Reset(); err == nil || u.bulkWrite == nil || ResidualQueues() != base+1 {
		t.Fatal("失败批次未登记")
	}
	u.Release()
	if err := u.Testing(true); err != nil {
		t.Fatal(err)
	}
	u.Reset()
	if ResidualQueues() != base {
		t.Fatal("测试模式清理残留时不应保留队列")
	}
}

func TestWriteAccountingProgramError(t *testing.T) {
	old := SaveErrorHandle
	t.Cleanup(func() { SaveErrorHandle = old })
	base := ResidualQueues()
	u := newBWRetryUpdater(t, &bwRetryBulk{}, &bwValuesModel{data: map[int32]int64{}})
	u.bulkWrite = &bwRetryBulk{failN: -1}
	u.Reset()
	u.Release()
	SaveErrorHandle = func(_ *Updater, err error) (SaveErrorType, error) { return SaveErrorTypeProgram, err }
	if err := u.Unload(); err == nil || u.bulkWrite != nil || ResidualQueues() != base {
		t.Fatalf("程序级错误应清队列并保留卸载错误，实得 %v", err)
	}
}
