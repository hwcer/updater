package updater

import (
	"errors"
	"testing"

	"github.com/hwcer/cosgo/schema"
	"github.com/hwcer/updater/dataset"
	"github.com/hwcer/updater/operator"
)

// 本文件钉的多数是**静默失效**：跑一遍看不出来，线上表现为"数据莫名其妙没了"。

type mountPlayer struct{ uid string }

func (p *mountPlayer) Id() string { return p.uid }

type mountRow struct {
	Id     string `json:"_id" bson:"_id"`
	IID    int32  `json:"iid" bson:"iid"`
	Val    int64  `json:"val" bson:"val"`
	Status int32  `json:"status" bson:"status"`
}

// mountModel 假的临时数据模型：库在内存里，只记录 Getter/Setter 被调了几次。
type mountModel struct {
	rows   map[string]*mountRow
	err    error //非空时 Getter 直接报错
	getter int
	setter int
}

func newMountModel(ids ...string) *mountModel {
	m := &mountModel{rows: map[string]*mountRow{}}
	for _, id := range ids {
		m.rows[id] = &mountRow{Id: id}
	}
	return m
}

func (m *mountModel) TableName() string { return "mount_test_table" }

func (m *mountModel) Schema() *schema.Schema {
	s, _ := schema.Parse(&mountRow{})
	return s
}

func (m *mountModel) Upsert(*Updater, *operator.Operator) bool { return false }

func (m *mountModel) Getter(_ *Updater, data *dataset.Collection, keys []string) error {
	m.getter++
	if m.err != nil {
		return m.err
	}
	for _, k := range keys {
		if row, ok := m.rows[k]; ok {
			data.Receive(k, row)
		}
	}
	return nil
}

func (m *mountModel) Setter(_ *Updater, bulkWrite BulkWrite, _id string, dirty dataset.Update, _ []string) error {
	m.setter++
	bulkWrite.Update(m, dirty, _id)
	return nil
}

// mountBulk 假的 BulkWrite：只计数，不写库。
type mountBulk struct {
	updates []string
	inserts int
	deletes int
	submits int
}

func (b *mountBulk) Submit() error { b.submits++; return nil }
func (b *mountBulk) Update(_ any, _ any, where ...any) {
	b.updates = append(b.updates, where[0].(string))
}
func (b *mountBulk) Insert(_ any, documents ...any) { b.inserts += len(documents) }
func (b *mountBulk) Delete(_ any, where ...any)     { b.deletes += len(where) }
func (b *mountBulk) String() string                 { return "" }

func newMountUpdater(t *testing.T) (*Updater, *mountBulk) {
	t.Helper()
	bw := &mountBulk{}
	old := Config.BulkWrite
	Config.BulkWrite = func(*Updater) BulkWrite { return bw }
	t.Cleanup(func() { Config.BulkWrite = old })

	u := Default.New(&mountPlayer{uid: "mount_uid"})
	if _, err := u.Loading(); err != nil {
		t.Fatalf("Loading:%v", err)
	}
	u.Reset()
	return u, bw
}

// 🔴 Select 必须置 StatusChanged，否则 Updater.data() 开头那道闸门直接返回、Getter 永不调用。
// 症状是"Select 了、Data 了、Get 拿到 nil，还不报错"，排查方向会全歪到"库里没这条"。
func TestMountSelectTriggersGetter(t *testing.T) {
	u, _ := newMountUpdater(t)
	m := newMountModel("row1")
	coll, err := u.Mounts.Load(m)
	if err != nil {
		t.Fatalf("Mount:%v", err)
	}

	coll.Select("row1")
	if err = u.Data(); err != nil {
		t.Fatalf("Data:%v", err)
	}
	if m.getter == 0 {
		t.Fatal("Getter 未被调用：Select 没有置 StatusChanged，Updater.data() 空转返回")
	}
	if coll.Get("row1") == nil {
		t.Fatal("Select→Data 之后取不到数据")
	}
	//已在内存的 key 不重复查库
	coll.Select("row1")
	_ = u.Data()
	if m.getter != 1 {
		t.Fatalf("已在内存的 key 不应重复查库,Getter 调用次数=%d", m.getter)
	}
}

// Mount 带 key 时当场查库，等价于 Select + Data 一步到位。
func TestMountWithKeysLoadsImmediately(t *testing.T) {
	u, _ := newMountUpdater(t)
	m := newMountModel("row1", "row2")

	coll, err := u.Mounts.Load(m, "row1", "row2")
	if err != nil {
		t.Fatalf("Mount:%v", err)
	}
	if m.getter != 1 {
		t.Fatalf("带 key 的 Mount 应当场查一次库,Getter 调用次数=%d", m.getter)
	}
	if coll.Get("row1") == nil || coll.Get("row2") == nil {
		t.Fatal("Mount 返回时数据就该在手上")
	}

	//长命场景:后续请求反复这么调,已在内存的 key 不重复查库
	again, err := u.Mounts.Load(m, "row1")
	if err != nil {
		t.Fatalf("Mount 幂等:%v", err)
	}
	if again != coll {
		t.Fatal("重复 Mount 应返回同一句柄")
	}
	if m.getter != 1 {
		t.Fatalf("已在内存的 key 不该重复查库,Getter 调用次数=%d", m.getter)
	}

	//没带 key 就不该碰数据库
	u2, _ := newMountUpdater(t)
	m2 := newMountModel("row1")
	if _, err = u2.Mounts.Load(m2); err != nil {
		t.Fatalf("Mount:%v", err)
	}
	if m2.getter != 0 {
		t.Fatal("不带 key 的 Mount 不该预加载")
	}
}

// 挂载与取数是两码事：查库失败不影响挂载，句柄照常可用，重试一次就好。
func TestMountGetterErrorKeepsMount(t *testing.T) {
	u, _ := newMountUpdater(t)
	m := newMountModel("row1")
	m.err = errors.New("db down")

	coll, err := u.Mounts.Load(m, "row1")
	if err == nil {
		t.Fatal("Getter 报错时 Mount 应把错误返回出来")
	}
	if coll == nil {
		t.Fatal("查库失败不该连句柄一起吞掉:挂载本身是成功的")
	}
	if u.Mounts.Get(m) != coll {
		t.Fatal("句柄应当已经挂上")
	}

	//重试:同一个句柄上再来一次就好
	m.err = nil
	coll.Select("row1")
	if err = coll.Data(); err != nil {
		t.Fatalf("重试取数:%v", err)
	}
	if coll.Get("row1") == nil {
		t.Fatal("重试之后应当取到数据")
	}
}

// Val 取数值字段（默认 dataset.Fields.VAL）；Count 按 iid 统计，且**只覆盖内存里的部分**。
func TestMountValAndCount(t *testing.T) {
	u, _ := newMountUpdater(t)
	m := newMountModel("row1", "row2", "row3")
	m.rows["row1"].IID, m.rows["row1"].Val = 101, 7
	m.rows["row2"].IID, m.rows["row2"].Val = 102, 3
	m.rows["row3"].IID, m.rows["row3"].Val = 101, 5

	coll, err := u.Mounts.Load(m, "row1", "row2") //故意不拉 row3
	if err != nil {
		t.Fatalf("Mount:%v", err)
	}

	if got := coll.Val("row1"); got != 7 {
		t.Fatalf("Val 应取 val 字段,期望 7 实际 %d", got)
	}
	if got := coll.Val("nosuchrow"); got != 0 {
		t.Fatalf("文档不存在应返回 0,实际 %d", got)
	}
	if got := coll.Count(101); got != 1 {
		t.Fatalf("Count(101) 期望 1(row3 没拉进来) 实际 %d", got)
	}
	if got := coll.Count(0); got != 2 {
		t.Fatalf("Count(0) 统计全部,期望 2 实际 %d", got)
	}

	//🔴 不完全统计:把 row3 拉进来,同一个 Count 就变了 —— 它统计的是内存不是库
	coll.Select("row3")
	if err = coll.Data(); err != nil {
		t.Fatalf("Data:%v", err)
	}
	if got := coll.Count(101); got != 2 {
		t.Fatalf("拉进来之后 Count(101) 期望 2 实际 %d", got)
	}
}

// 临时句柄与全局句柄同批次：改动先进共享 bulkWrite，直到 Updater.Submit 才一次提交。
func TestMountSubmitSharesBulkWrite(t *testing.T) {
	u, bw := newMountUpdater(t)
	m := newMountModel("row1")
	coll, _ := u.Mounts.Load(m)
	coll.Select("row1")
	if err := u.Data(); err != nil {
		t.Fatalf("Data:%v", err)
	}

	if op := coll.Update("row1", dataset.Update{"status": int32(2)}); op == nil {
		t.Fatalf("Update 应产出 operator:%v", u.Error)
	}
	if len(bw.updates) != 0 || bw.submits != 0 {
		t.Fatal("入队阶段不该产生任何写库动作")
	}

	if _, err := u.Submit(); err != nil {
		t.Fatalf("Submit:%v", err)
	}
	if len(bw.updates) != 1 || bw.updates[0] != "row1" {
		t.Fatalf("脏数据没有经 model.Setter 写进 bulkWrite:%v", bw.updates)
	}
	if bw.submits != 1 {
		t.Fatalf("bulkWrite 应恰好提交一次,实际 %d 次", bw.submits)
	}
}

// 请求失败时临时数据也不许落库（与全局句柄同生共死）。
func TestMountSubmitAbortsOnError(t *testing.T) {
	u, bw := newMountUpdater(t)
	m := newMountModel("row1")
	coll, _ := u.Mounts.Load(m)
	coll.Select("row1")
	_ = u.Data()
	_ = coll.Update("row1", dataset.Update{"status": int32(2)})

	_ = u.Errorf("业务层报错")
	if _, err := u.Submit(); err == nil {
		t.Fatal("u.Error 非空时 Submit 应返回错误")
	}
	if bw.submits != 0 {
		t.Fatal("请求已失败,bulkWrite 不该提交")
	}
}

// 🔴 defer u.Mounts.Remove(...) 在 **handler 返回时**执行，框架 Submit 排在那之后。
// Mounts.Remove 当场摘除的话这次改动就永远写不出去 —— 所以它只打标记，摘除留到 Release，
// 短流程照样走完 Data/verify/submit 全套。
func TestMountRemoveDefersToRelease(t *testing.T) {
	u, bw := newMountUpdater(t)
	m := newMountModel("row1")
	coll, err := u.Mounts.Load(m, "row1")
	if err != nil {
		t.Fatalf("Mount:%v", err)
	}
	_ = coll.Update("row1", dataset.Update{"status": int32(3)})

	u.Mounts.Remove(m) //模拟 handler 里的 defer:此刻框架还没 Submit
	if u.Mounts.Get(m) != coll {
		t.Fatal("Remove 只该打标记,句柄要留到请求走完")
	}
	if len(bw.updates) != 0 {
		t.Fatal("Remove 不该自己开旁路刷盘,落库统一走 submit")
	}

	if _, err = u.Submit(); err != nil {
		t.Fatalf("Submit:%v", err)
	}
	if len(bw.updates) != 1 {
		t.Fatal("已标记卸载的句柄仍要正常参与 submit,否则这次改动永久丢失")
	}

	u.Release()
	if u.Mounts.Get(m) != nil {
		t.Fatal("Release 之后才真正摘除")
	}
}

// 标记可撤销：同一请求内改主意再 Mount，句柄还给它。
func TestMountReloopCancelsRemove(t *testing.T) {
	u, _ := newMountUpdater(t)
	m := newMountModel("row1")
	coll, _ := u.Mounts.Load(m, "row1")

	u.Mounts.Remove(m)
	again, err := u.Mounts.Load(m)
	if err != nil {
		t.Fatalf("Mount:%v", err)
	}
	if again != coll {
		t.Fatal("应取回同一句柄")
	}

	u.Release()
	if u.Mounts.Get(m) != coll {
		t.Fatal("重新 Mount 应撤销卸载标记")
	}
}

// 长命句柄跨请求驻留：release 只清 dirty，内存数据留着。
func TestMountSurvivesRequestBoundary(t *testing.T) {
	u, _ := newMountUpdater(t)
	m := newMountModel("row1")
	coll, _ := u.Mounts.Load(m)
	coll.Select("row1")
	if err := u.Data(); err != nil {
		t.Fatalf("Data:%v", err)
	}

	//一次完整的请求边界
	if _, err := u.Submit(); err != nil {
		t.Fatalf("Submit:%v", err)
	}
	u.Release()
	u.Reset()

	if coll.Get("row1") == nil {
		t.Fatal("长命句柄跨请求丢了内存:release 不该清 dataset")
	}
	again, err := u.Mounts.Load(m)
	if err != nil {
		t.Fatalf("Mount 幂等取回失败:%v", err)
	}
	if again != coll {
		t.Fatal("重复 Mount 应返回同一句柄")
	}
	if m.getter != 1 {
		t.Fatalf("跨请求不该重新查库,Getter 调用次数=%d", m.getter)
	}
}

// 与已注册的全局模型重名必须报错：撞名就是同一张表两个句柄各写各的，静默数据竞争。
func TestMountRejectsRegisteredName(t *testing.T) {
	u, _ := newMountUpdater(t)
	m := newMountModel()

	//真实注册一个同名正式模型（不带 IType，不碰路由表；测试结束恢复注册表）
	backup := Default.modelsRank
	if err := Register(ParserTypeCollection, RAMTypeAlways, newMountModel()); err != nil {
		t.Fatalf("Register:%v", err)
	}
	defer func() { Default.modelsRank = backup }()

	if _, err := u.Mounts.Load(m); err == nil {
		t.Fatal("与全局模型重名的 Mount 应报错")
	}
}

// Unload 清空挂载表；**未经 Submit 的改动不会被它写出去**。
//
// 挂载现在走完整的 operator 流水线：改动先入队，verify 才进内存、submit 才进 bulkWrite。
// 请求没跑完就下线，那些 operator 本来就不该落库 —— 与全局句柄同一口径。
func TestMountUnloadClearsMounts(t *testing.T) {
	u, bw := newMountUpdater(t)
	m := newMountModel("row1")
	coll, _ := u.Mounts.Load(m, "row1")
	coll.Update("row1", dataset.Update{"status": int32(4)}) //只入队,没 Submit

	if err := u.Unload(); err != nil {
		t.Fatalf("Unload:%v", err)
	}
	if len(bw.updates) != 0 {
		t.Fatal("没跑完的请求不该被下线流程顺手落库")
	}
	if u.Mounts.tables != nil {
		t.Fatal("Unload 应清空挂载表")
	}
}

// 🔴 改动**先变成 operator 入队**，verify 之后才写进内存 —— 不再直接改内存。
func TestMountUpdateGoesThroughOperator(t *testing.T) {
	u, _ := newMountUpdater(t)
	m := newMountModel("row1")
	m.rows["row1"].Val = 1
	coll, err := u.Mounts.Load(m, "row1")
	if err != nil {
		t.Fatalf("Mount:%v", err)
	}

	op := coll.Update("row1", dataset.Update{"val": int64(9)})
	if op == nil {
		t.Fatalf("Update 应产出 operator:%v", u.Error)
	}
	if got := coll.Val("row1"); got != 1 {
		t.Fatalf("入队阶段不该已经改了内存,val=%d", got)
	}

	if err = u.Verify(); err != nil {
		t.Fatalf("Verify:%v", err)
	}
	if got := coll.Val("row1"); got != 9 {
		t.Fatalf("verify 之后才该生效,val=%d", got)
	}
}

// 下发客户端与否由"模型有没有声明 ModelIType"决定，没有开关：
// 没声明 → operator 不进 Updater.dirty，客户端认不出这种无主变更；
// 声明了 → 与普通道具变更一样下发，且 op.IType 带得上。
//
// 两种情况下 Operators() 都取得到 —— 它读的是 statement.cache，
// verify 之后、submit 之前有效。
func TestMountForwardByModelIType(t *testing.T) {
	//没声明:不下发
	u, _ := newMountUpdater(t)
	m := newMountModel("row1")
	coll, _ := u.Mounts.Load(m, "row1")
	coll.Update("row1", dataset.Update{"status": int32(1)})

	if len(coll.Operators()) != 0 {
		t.Fatal("verify 之前 cache 是空的")
	}
	if err := u.Verify(); err != nil {
		t.Fatalf("Verify:%v", err)
	}
	if len(coll.Operators()) != 1 {
		t.Fatalf("Verify 之后应取得到 1 条,实际 %d", len(coll.Operators()))
	}
	if coll.Operators()[0].IType != 0 {
		t.Fatal("模型没声明 ModelIType 时 op.IType 应为 0")
	}

	ops, err := u.Submit()
	if err != nil {
		t.Fatalf("Submit:%v", err)
	}
	if len(ops) != 0 {
		t.Fatalf("没声明 IType 的挂载不该下发客户端,实际 %d 条", len(ops))
	}
	if len(coll.Operators()) != 0 {
		t.Fatal("submit 之后 cache 已交出并置空")
	}

	//声明了:走通用更新
	u2, _ := newMountUpdater(t)
	m2 := &mountITypeModel{mountModel: *newMountModel("row1")}
	coll2, _ := u2.Mounts.Load(m2, "row1")
	coll2.Update("row1", dataset.Update{"status": int32(1)})
	ops2, err := u2.Submit()
	if err != nil {
		t.Fatalf("Submit:%v", err)
	}
	if len(ops2) != 1 {
		t.Fatalf("声明了 IType 应下发 1 条,实际 %d", len(ops2))
	}
	if ops2[0].IType != mountTestITypeId {
		t.Fatalf("op.IType 期望 %d 实际 %d", mountTestITypeId, ops2[0].IType)
	}
	if ops2[0].IID != 0 {
		t.Fatalf("挂载没有 iid,IID 应为 0,实际 %d", ops2[0].IID)
	}
	if ops2[0].OID != "row1" {
		t.Fatalf("OID 应当是文档 _id,实际 %q", ops2[0].OID)
	}
}

// Insert 也走 operator：入队 → verify 进内存 → submit 进 bulkWrite。
func TestMountInsertGoesThroughOperator(t *testing.T) {
	u, bw := newMountUpdater(t)
	m := newMountModel() //库里空的
	coll, _ := u.Mounts.Load(m)

	if op := coll.Insert(&mountRow{Id: "row9", Val: 3}); op == nil {
		t.Fatalf("Insert 应产出 operator:%v", u.Error)
	}
	if coll.Has("row9") {
		t.Fatal("入队阶段不该已经进内存")
	}
	if _, err := u.Submit(); err != nil {
		t.Fatalf("Submit:%v", err)
	}
	if !coll.Has("row9") {
		t.Fatal("Submit 之后应当在内存里")
	}
	if bw.inserts != 1 {
		t.Fatalf("应有 1 条插入进 bulkWrite,实际 %d", bw.inserts)
	}
}

// Receive：把已经在手上的文档直接塞进内存，后续 Select 会跳过它、不再查库。
// 挂载当缓存用时靠它——否则"刚亲手写进去的数据"还得照着 _id 再查一遍。
func TestMountReceiveSkipsGetter(t *testing.T) {
	u, _ := newMountUpdater(t)
	m := newMountModel() //库里空的:证明数据确实来自 Receive 而不是查库
	coll, err := u.Mounts.Load(m)
	if err != nil {
		t.Fatalf("Mount:%v", err)
	}

	coll.Receive("row1", &mountRow{Id: "row1", Val: 9})
	if coll.Get("row1") == nil {
		t.Fatal("Receive 之后应当立即取得到")
	}
	if got := coll.Val("row1"); got != 9 {
		t.Fatalf("Val 期望 9 实际 %d", got)
	}

	coll.Select("row1")
	if err = u.Data(); err != nil {
		t.Fatalf("Data:%v", err)
	}
	if m.getter != 0 {
		t.Fatal("Receive 进来的 key 不该再查库")
	}

	//塞进来的只在内存,不记脏、不落库
	if _, err = u.Submit(); err != nil {
		t.Fatalf("Submit:%v", err)
	}
	//改一笔才该落库
	if op := coll.Update("row1", dataset.Update{"status": int32(1)}); op == nil {
		t.Fatalf("Update 应产出 operator:%v", u.Error)
	}
}

// 🔴 挂载的 ram 必须是 Maybe，不能是 Always。
//
// Reload 之后 Collection.loading 会跑一次 Getter(nil) 并把 statement.loader 置真；
// 而 statement.has 里有一条 `ram == Always && loader` 的短路 —— 一旦命中，
// Select 会认为"全都在内存里"而跳过每一个 key，Data 永远不执行、Get 全返回 nil，
// 且**一声不吭**。这条用例在 ram=Always 下会失败。
func TestMountSelectStillWorksAfterReload(t *testing.T) {
	u, _ := newMountUpdater(t)
	m := newMountModel("row1")
	coll, err := u.Mounts.Load(m, "row1")
	if err != nil {
		t.Fatalf("Mount:%v", err)
	}
	if coll.Get("row1") == nil {
		t.Fatal("挂载时就该取到")
	}

	if err = u.Reload(); err != nil {
		t.Fatalf("Reload:%v", err)
	}
	if coll.Get("row1") != nil {
		t.Fatal("Reload 应当丢掉内存数据")
	}

	coll.Select("row1")
	if err = u.Data(); err != nil {
		t.Fatalf("Data:%v", err)
	}
	if coll.Get("row1") == nil {
		t.Fatal("Reload 之后 Select 应当能重新拉回来:ram 取 Always 会让 has 短路、Select 全被跳过")
	}
}

// mountITypeModel 主动声明 ModelIType/ModelIMax 的挂载模型。
type mountITypeModel struct {
	mountModel
}

var _ ModelIType = (*mountITypeModel)(nil)
var _ ModelIMax = (*mountITypeModel)(nil)

// IType 传 0 时返回本模型的默认 IType —— ModelIType 的约定，挂载补 op.IType 靠它。
func (m *mountITypeModel) IType(iid int32) int32 {
	if iid == 0 || iid == 777 {
		return mountTestITypeId
	}
	return 0
}
func (m *mountITypeModel) IMax(int32) int64 { return 66 }

const mountTestITypeId int32 = 990001

func TestMountRemoveAppliedOnSubmit(t *testing.T) {
	u, _ := newMountUpdater(t)
	m := newMountModel("row1")
	coll, err := u.Mounts.Load(m, "row1")
	if err != nil {
		t.Fatalf("Mount:%v", err)
	}
	coll.Remove("row1")
	if coll.Get("row1") == nil {
		t.Fatal("Remove 只是入队,此刻还该在内存里")
	}
	if _, err = u.Submit(); err != nil {
		t.Fatalf("Submit:%v", err)
	}
	if coll.Get("row1") != nil {
		t.Fatal("Submit 之后应当已从内存摘除")
	}
}

// Insert 的 _id 从对象上取：取不到直接报错，不会静默插进一条没有主键的记录。
func TestMountInsertRequiresObjectId(t *testing.T) {
	u, _ := newMountUpdater(t)
	coll, _ := u.Mounts.Load(newMountModel())

	if op := coll.Insert(&mountRow{Val: 3}); op != nil { //没有 Id
		t.Fatal("对象没有 _id 时 Insert 应当报错")
	}
	if u.Error == nil {
		t.Fatal("应当置 Updater.Error")
	}
}

// Insert 的 op.Value 取对象上的数值字段（模型声明 ModelIType、operator 下发客户端时，
// 对面按道具变更渲染，留 0 会显示成"+0"）；取不到按 1。
func TestMountInsertOperatorValue(t *testing.T) {
	u, _ := newMountUpdater(t)
	coll, _ := u.Mounts.Load(newMountModel())

	op := coll.Insert(&mountRow{Id: "row9", Val: 7})
	if op == nil {
		t.Fatalf("Insert:%v", u.Error)
	}
	if op.Value != 7 {
		t.Fatalf("Value 应取 val 字段,期望 7 实际 %d", op.Value)
	}

	//字段存在就取它的值,哪怕是 0 —— 与 Collection.New 同口径,
	//只有"对象上压根没有这个字段"才回落 1
	op2 := coll.Insert(&mountRow{Id: "row8"})
	if op2 == nil {
		t.Fatalf("Insert:%v", u.Error)
	}
	if op2.Value != 0 {
		t.Fatalf("字段存在且为 0 时就该是 0,实际 %d", op2.Value)
	}
}

// 🔴 Mount.Submit 必须用**独立**的 BulkWrite。
//
// Updater 那份是共享的，里面装着玩家数据的改动 —— 提交它等于把整个请求提前落库，
// 那不叫单表提交。这条测试同时钉住两件事：本表确实落了库、共享那份**一次都没被提交**。
func TestMountSubmitUsesIsolatedBulkWrite(t *testing.T) {
	var made []*mountBulk
	old := Config.BulkWrite
	Config.BulkWrite = func(*Updater) BulkWrite {
		b := &mountBulk{}
		made = append(made, b)
		return b
	}
	t.Cleanup(func() { Config.BulkWrite = old })

	u := Default.New(&mountPlayer{uid: "mount_uid"})
	if _, err := u.Loading(); err != nil {
		t.Fatalf("Loading:%v", err)
	}
	u.Reset()
	shared := u.BulkWrite() //先把共享那份造出来,made[0] 就是它
	if len(made) != 1 || made[0] != shared {
		t.Fatalf("共享 BulkWrite 没按预期创建:%d", len(made))
	}

	m := newMountModel("row1")
	coll, err := u.Mounts.Load(m, "row1")
	if err != nil {
		t.Fatalf("Mount:%v", err)
	}
	if op := coll.Update("row1", dataset.Update{"val": int64(7)}); op == nil {
		t.Fatalf("Update:%v", u.Error)
	}

	if err = coll.Submit(); err != nil {
		t.Fatalf("Submit:%v", err)
	}
	if m.setter == 0 {
		t.Fatal("Submit 应当把改动经 model.Setter 写出去")
	}
	if len(made) != 2 {
		t.Fatalf("Submit 应当另造一份 BulkWrite,实际创建了 %d 份", len(made))
	}
	if made[1].submits != 1 {
		t.Fatalf("独立那份应当被提交一次,实际 %d", made[1].submits)
	}
	//🔴 核心断言:共享那份一次都不能被提交,否则玩家数据被捎带落库
	if shared.(*mountBulk).submits != 0 {
		t.Fatal("共享 BulkWrite 被提交了 —— 玩家数据会跟着一起落库")
	}

	//已经落过库,整体提交时不该再写一遍
	before := m.setter
	if _, err = u.Submit(); err != nil {
		t.Fatalf("Submit:%v", err)
	}
	if m.setter != before {
		t.Fatalf("整体提交又写了一遍,setter %d → %d", before, m.setter)
	}
}

// Submit 之后请求仍可能失败回滚 —— 那时内存必须还是新值（已落库，与库一致）。
func TestMountSubmitKeepsMemoryOnRollback(t *testing.T) {
	u, _ := newMountUpdater(t)
	m := newMountModel("row1")
	coll, err := u.Mounts.Load(m, "row1")
	if err != nil {
		t.Fatalf("Mount:%v", err)
	}
	if op := coll.Update("row1", dataset.Update{"val": int64(7)}); op == nil {
		t.Fatalf("Update:%v", u.Error)
	}
	if err = coll.Submit(); err != nil {
		t.Fatalf("Submit:%v", err)
	}
	//模拟业务失败:不调 u.Submit(),直接 Release
	u.Release()
	if got := coll.Val("row1"); got != 7 {
		t.Fatalf("回滚后内存应保持已落库的新值 7,实际 %d —— 内存与库不一致", got)
	}
}

// 没有改动时 Submit 不该打库 —— 业务不必自己判断"这次到底改没改"，重复调用也是零成本。
func TestMountSubmitNoopWhenClean(t *testing.T) {
	var made []*mountBulk
	old := Config.BulkWrite
	Config.BulkWrite = func(*Updater) BulkWrite {
		b := &mountBulk{}
		made = append(made, b)
		return b
	}
	t.Cleanup(func() { Config.BulkWrite = old })

	u := Default.New(&mountPlayer{uid: "mount_uid"})
	if _, err := u.Loading(); err != nil {
		t.Fatalf("Loading:%v", err)
	}
	u.Reset()
	m := newMountModel("row1")
	coll, err := u.Mounts.Load(m, "row1")
	if err != nil {
		t.Fatalf("Mount:%v", err)
	}

	//一次改动都没有
	if err = coll.Submit(); err != nil {
		t.Fatalf("Submit:%v", err)
	}
	if len(made) != 0 {
		t.Fatalf("没有脏数据不该造 BulkWrite,实际造了 %d 份", len(made))
	}

	//改一笔,提交;再提交一次应当是空操作
	if op := coll.Update("row1", dataset.Update{"val": int64(1)}); op == nil {
		t.Fatalf("Update:%v", u.Error)
	}
	if err = coll.Submit(); err != nil {
		t.Fatalf("Submit:%v", err)
	}
	if len(made) != 1 {
		t.Fatalf("应当只造一份 BulkWrite,实际 %d", len(made))
	}
	if err = coll.Submit(); err != nil {
		t.Fatalf("重复 Submit:%v", err)
	}
	if len(made) != 1 {
		t.Fatalf("重复 Submit 不该再打库,BulkWrite 份数 %d", len(made))
	}
}

// flakyBulk 前 N 次 Submit 失败的假 BulkWrite
type flakyBulk struct {
	mountBulk
	failLeft int
}

func (b *flakyBulk) Submit() error {
	b.submits++
	if b.failLeft > 0 {
		b.failLeft--
		return errors.New("db down")
	}
	return nil
}

// 🔴 回归:Mount.Submit 的 bulk.Submit 失败不得"假成功"——dataset.Save 已消费脏
// 标记、载荷已入队,旧实现把失败队列随作用域丢弃,业务按注释"要么重试"再调时
// Dirty()==0 静默空转,改动永久丢失(内存新、库旧)。修复后队列挂在句柄上跨请求重试
func TestMountSubmitFailureRetainsBulkForRetry(t *testing.T) {
	base := ResidualQueues()
	u, _ := newMountUpdater(t)
	m := newMountModel("row1")
	coll, err := u.Mounts.Load(m)
	if err != nil {
		t.Fatalf("Mount:%v", err)
	}
	coll.Select("row1")
	if err := u.Data(); err != nil {
		t.Fatalf("Data:%v", err)
	}
	if op := coll.Update("row1", dataset.Update{"val": int64(7)}); op == nil {
		t.Fatalf("Update 应产出 operator:%v", u.Error)
	}
	if err := u.Verify(); err != nil {
		t.Fatalf("Verify:%v", err)
	}

	bw := &flakyBulk{failLeft: 2}
	old := Config.BulkWrite
	Config.BulkWrite = func(*Updater) BulkWrite { return bw }
	t.Cleanup(func() { Config.BulkWrite = old })

	if err := coll.Submit(); err == nil {
		t.Fatal("bulk.Submit 失败应返回错误")
	}
	if ResidualQueues() != base+1 {
		t.Fatal("挂载独立提交失败应登记一次")
	}
	if err := coll.Submit(); err == nil || bw.submits != 1 {
		t.Fatal("同一请求重复提交不应重试独立队列")
	}
	u.Release()
	if err := u.Reset(); err == nil || bw.submits != 2 || coll.bulk == nil {
		t.Fatal("独立队列重试失败应拒绝请求并保留队列")
	}
	u.Release()
	if err := u.Reset(); err != nil || bw.submits != 3 {
		t.Fatalf("独立队列重试失败 %v", err)
	}
	if coll.bulk != nil {
		t.Fatal("重试成功后遗留队列应清空")
	}
	if ResidualQueues() != base {
		t.Fatal("挂载重试成功后应清除残留")
	}
}
