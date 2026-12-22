package updater

import (
	"testing"

	"github.com/hwcer/logger"
)

// Add/Sub 跳过无效参数和未注册模型，不设置 u.Error。

func newMinimalUpdater(t *testing.T) *Updater {
	t.Helper()
	mg := New()
	//7777 映射到未注册的 IType 9999,构造真实的"模型未注册"路由失败
	mg.Config.IType = func(iid int32) int32 {
		if iid == 7777 {
			return 9999
		}
		return 9001
	}
	mg.Config.BulkWrite = func(*Updater) BulkWrite { return &bwRetryBulk{} }
	if err := mg.Register(ParserTypeValues, RAMTypeAlways, &bwValuesModel{data: map[int32]int64{100: 50}}, testIType(9001)); err != nil {
		t.Fatal(err)
	}
	u := mg.New(&managePlayer{uid: "addsub_route_uid"})
	if _, err := u.Loading(); err != nil {
		t.Fatal(err)
	}
	return u
}

// 0/负值与未注册模型(路由失败)一律跳过:不置错、不改数据、Submit 照常成功
func TestAddSubInvalidArgsSkipSilently(t *testing.T) {
	u := newMinimalUpdater(t)
	defer u.Release()
	u.Reset()

	// iid<=0
	u.Add(0, 10)
	u.Sub(0, 10)
	u.Add(-3, 5)
	// num<=0
	u.Add(100, 0)
	u.Sub(100, 0)
	u.Add(100, -5)
	u.Sub(100, -5)
	// 路由失败:未注册模型的正数 iid
	u.Add(7777, 10)
	u.Sub(7777, 10)

	if u.Error != nil {
		t.Fatalf("以上全部应静默跳过,不得置 u.Error:%v", u.Error)
	}
	if got := u.Val(100); got != 50 {
		t.Fatalf("数据应保持不变,期望 50 实际 %d", got)
	}
	if _, err := u.Submit(); err != nil {
		t.Fatalf("存在跳过操作时 Submit 不应失败:%v", err)
	}
}

type debugSkipEntity struct{ reads int }

func (e *debugSkipEntity) Id() string {
	e.reads++
	return "test"
}

// 通过 Id 的读取次数检查日志参数是否求值。只检查输出无法发现先捕栈再过滤的问题。
func TestDebugSkipLevel(t *testing.T) {
	defer logger.SetLevel(logger.GetLevel())
	for _, tc := range []struct {
		level logger.Level
		want  int
	}{
		{logger.LevelTrace, 1},
		{logger.LevelDebug, 1},
		{logger.LevelInfo, 0},
		{logger.LevelWarn, 0},
		{logger.LevelError, 0},
	} {
		logger.SetLevel(tc.level)
		e := &debugSkipEntity{}
		u := &Updater{entity: e}
		u.Add(0, 1)
		if e.reads != tc.want {
			t.Errorf("%v 级别读取 Id %d 次，预期 %d 次", tc.level, e.reads, tc.want)
		}
	}
}

// DEBUG 开启时跳过路径照常工作,日志路径(捕栈)不得 panic
func TestAddSubDebugSkipNoPanic(t *testing.T) {
	old := logger.GetLevel()
	logger.SetLevel(logger.LevelDebug)
	defer logger.SetLevel(old)

	u := newMinimalUpdater(t)
	defer u.Release()
	u.Reset()

	u.Add(0, 10)
	u.Sub(7777, 10)
	if u.Error != nil {
		t.Fatalf("DEBUG 级下跳过同样不得置错:%v", u.Error)
	}
	if got := u.Val(100); got != 50 {
		t.Fatalf("数据应保持不变,实际 %d", got)
	}
}

// 正常路径不受影响:已注册 iid 的 Add/Sub 照常工作
func TestAddSubRegisteredModelWorks(t *testing.T) {
	u := newMinimalUpdater(t)
	defer u.Release()
	u.Reset()

	u.Sub(100, 30)
	if err := u.Verify(); err != nil {
		t.Fatalf("verify:%v", err)
	}
	if got := u.Val(100); got != 20 {
		t.Fatalf("扣除后应为 20,实际 %d", got)
	}
	u.Add(100, 5)
	if err := u.Verify(); err != nil {
		t.Fatalf("verify:%v", err)
	}
	if got := u.Val(100); got != 25 {
		t.Fatalf("加回后应为 25,实际 %d", got)
	}
}
