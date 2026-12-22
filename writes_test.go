package updater

import "testing"

func TestWriteAccounting(t *testing.T) {
	base, seq := ResidualQueues(), WriteSequence()
	bw := &bwRetryBulk{failN: 2}
	u := newBWRetryUpdater(t, bw, &bwValuesModel{data: map[int32]int64{}})
	u.Reset()
	u.Add(100, 1)
	if _, err := u.Submit(); err == nil {
		t.Fatal("首次提交应失败")
	}
	u.Release()
	if ResidualQueues() != base+1 || WriteSequence() != seq+1 {
		t.Fatal("首次失败应登记一个残留队列和一次提交")
	}
	u.Reset()
	if ResidualQueues() != base+1 || WriteSequence() != seq+2 {
		t.Fatal("重试失败只应增加写入序号")
	}
	if err := u.Unload(); err != nil {
		t.Fatal(err)
	}
	// Values.unload 会再构造一个尾批，残留和尾批各调用一次 Submit。
	if ResidualQueues() != base || bw.submits != 4 || WriteSequence() != seq+4 {
		t.Fatalf("卸载后残留 %d，提交 %d 次，序号增量 %d", ResidualQueues()-base, bw.submits, WriteSequence()-seq)
	}
	MarkWrite()
	if WriteSequence() != seq+5 {
		t.Fatal("外部写入未登记")
	}
}

type settledBulk struct{ bwRetryBulk }

func (*settledBulk) Size() int { return 0 }

func TestWriteAccountingDiscard(t *testing.T) {
	base, seq := ResidualQueues(), WriteSequence()
	u := newBWRetryUpdater(t, &bwRetryBulk{}, &bwValuesModel{data: map[int32]int64{}})
	u.bulkWrite = &settledBulk{bwRetryBulk{failN: 1}}
	if _, err := u.flushResidual(); err == nil || ResidualQueues() != base {
		t.Fatal("已逐条裁决的空批次必须回错，但不计入待重试数量")
	}
	u.bulkWrite = &bwRetryBulk{failN: -1}
	if retained, _ := u.flushResidual(); !retained || ResidualQueues() != base+1 {
		t.Fatal("失败批次未登记")
	}
	if err := u.Testing(true); err != nil {
		t.Fatal(err)
	}
	u.Reset()
	if ResidualQueues() != base || WriteSequence() != seq+2 {
		t.Fatal("测试模式清理残留时不应登记写入")
	}
}

func TestWriteAccountingProgramError(t *testing.T) {
	old := SaveErrorHandle
	t.Cleanup(func() { SaveErrorHandle = old })
	base := ResidualQueues()
	u := newBWRetryUpdater(t, &bwRetryBulk{}, &bwValuesModel{data: map[int32]int64{}})
	u.bulkWrite = &bwRetryBulk{failN: -1}
	u.Reset()
	SaveErrorHandle = func(_ *Updater, err error) (SaveErrorType, error) { return SaveErrorTypeProgram, err }
	if err := u.Unload(); err == nil || u.bulkWrite != nil || ResidualQueues() != base {
		t.Fatalf("程序级错误应清队列并保留卸载错误，实得 %v", err)
	}
}
