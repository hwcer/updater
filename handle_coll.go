package updater

import (
	"fmt"
	"strings"

	"github.com/hwcer/cosgo/schema"
	"github.com/hwcer/cosmo/update"
	"github.com/hwcer/logger"
	"github.com/hwcer/updater/dataset"
	"github.com/hwcer/updater/operator"
)

type CollectionModel interface {
	Upsert(update *Updater, op *operator.Operator) bool
	Schema() *schema.Schema
	Getter(update *Updater, data *dataset.Collection, keys []string) error
}

// CollectionWriter 自定义写库处理（可选）。**仅当落库形态不走「键级 $set/$unset on 已存在
// 文档」时才实现**——判据：miss 时能否用整文档 Insert 兜底（Collection 形态能：
// NewItem → itype creator 整文档 Insert，Setter 只在 Update 分支被调）。默认实现即键级
// $set + $unset（含「unset 与 dirty 父键冲突时跳过」防御），绝大多数模型无需实现本接口；
// 实现者必须加编译期断言（防签名漂移静默失效）。
type CollectionWriter interface {
	Setter(update *Updater, bulkWrite BulkWrite, _id string, dirty dataset.Update, unset []string) error
}

// defaultUpdatePayload 默认写库载荷：dirty 全进 $set、unset 进 $unset；unset 键与任一
// dirty 键路径重叠（相同或互为父子段前缀，任意深度、双向）时跳过——$set 与 $unset 修饰
// 重叠路径 Mongo 整单拒绝（code 40，Active 的 attach 整字段/子键混写同款冲突；同路径的
// 互斥 dataset 层已保证，这里兜跨层级）。保 set、丢 unset。Collection/Mount（where=_id）
// 与 Document（where=uid）共用。
// 🔴 无 unset 时返回裸 map[string]any（与既有自定义 Setter 的 data 形态一致，自定义
// BulkWrite 实现按 map 断言的兼容不破）；仅带 unset 时才组 update.Update。
func defaultUpdatePayload(dirty dataset.Update, unset []string) any {
	if len(unset) == 0 {
		return map[string]any(dirty)
	}
	up := update.NewFromMap(map[string]any(dirty))
	for _, k := range unset {
		overlap := false
		for d := range dirty {
			if d == k || strings.HasPrefix(d, k+".") || strings.HasPrefix(k, d+".") {
				overlap = true
				break
			}
		}
		if !overlap {
			up.Unset(k)
		}
	}
	return up
}

type CollectionModelValueJSName interface {
	GetValueJSName() string //获取value值的jsname
}

type Collection struct {
	statement
	name string
	// schema 首次取到后缓存。model 在 NewCollection 之后不再变,其 schema 也就固定,
	// 故无需失效。业务侧的 model.Schema() 常见实现是 `schema.Parse(this)` —— 自己不缓存,
	// 而 format 里每个 Set/Unset operator 都要取一次。
	schema  *schema.Schema
	model   CollectionModel
	remove  []string //需要移除内存的数据,仅仅RAMMaybe有效
	dataset *dataset.Collection
}

func NewCollection(u *Updater, m *Model) Handle {
	r := &Collection{}
	r.name = m.name
	r.model = m.model.(CollectionModel)
	r.statement = *newStatement(u, m, r.Has)
	return r
}

// ===================== Handle 接口公开方法 =====================

// Get 返回item,不可叠加道具只能使用oid获取
func (this *Collection) Get(key any) (r any) {
	if doc := this.Document(key); doc != nil {
		r = doc.Any()
	}
	return
}

// Val 点查单个文档的 val 值,不可叠加道具只能使用oid获取(传 iid 返回 0)
// 求某个 iid 的持有总量用 Count,不要用 Val
func (this *Collection) Val(key any) (r int64) {
	if oid, err := this.GetOID(key); err == nil {
		r, _ = this.val(oid)
	}
	return
}

func (this *Collection) Data() (err error) {
	if this.Updater.Error != nil {
		return this.Updater.Error
	}
	if len(this.keys) == 0 {
		return nil
	}
	keys := this.keys.ToString()
	if err = this.model.Getter(this.Updater, this.dataset, keys); err == nil {
		this.statement.date()
	}
	return
}

// Count 按 iid 汇总的持有总量,区别于 Val 的点查单个文档
// 可叠加道具一个 iid 只有一个文档,直接取其 val 值(等同 Val);
// 不可叠加道具(装备)一件一个文档、无法由 iid 定位,须扫描 dataset 按 iid 统计文档数,
// 统计含本次请求内尚未落库的新增(见 dataset.Collection.Count),代价 O(n)
// 取 iid 优先用 dataset.Model.GetIID(),模型未实现时才按 Fields.IID 字段名兜底
func (this *Collection) Count(iid int32) int64 {
	it := this.ITypeCollection(iid)
	if it == nil {
		return 0
	}
	if it.Stacked(iid) {
		return this.Val(iid) //可叠加 = 单文档点查(懒加载需业务先 Select+Data)
	}
	if this.statement.lazyScan("Collection", "Count") {
		return 0
	}
	return this.dataset.Count(func(doc *dataset.Document) bool {
		return docIID(doc) == iid
	})
}

// docIID 取文档的 iid
// 优先走 dataset.Model 接口(编译期约束),模型未实现时回落到 Fields.IID 字段名约定;
// 两者都取不到时返回 0,该文档不会被 Count 计入
func docIID(doc *dataset.Document) int32 {
	if m, ok := doc.Any().(dataset.Model); ok {
		return m.GetIID()
	}
	return doc.GetInt32(dataset.Fields.IID)
}

func (this *Collection) IMax(iid int32) int64 {
	return this.Updater.manage.IMax(this.model, iid)
}

func (this *Collection) IType(iid int32) IType {
	return this.Updater.manage.IType(this.model, iid)
}

func (this *Collection) Select(keys ...any) {
	for _, k := range keys {
		if oid, err := this.GetOID(k); err == nil {
			this.statement.Select(oid)
		} else {
			logger.Alert(err)
		}
	}
}

func (this *Collection) Parser() Parser {
	return ParserTypeCollection
}

// ===================== Handle 接口私有方法 =====================

func (this *Collection) increase(id int32, v int64) {
	field := this.Field()
	this.operator(operator.TypesAdd, id, field, v, nil)
}
func (this *Collection) decrease(id int32, v int64) {
	field := this.Field()
	this.operator(operator.TypesSub, id, field, v, nil)
}

func (this *Collection) save() (err error) {
	if this.Updater.BulkWrite() == nil {
		return ErrBulkWriteNotInitialize
	}
	return this.dataset.Save(newCollectionBulkWrite(this))
}

func (this *Collection) reset() {
	this.statement.reset()
	if this.dataset == nil {
		this.dataset = dataset.NewColl()
	}
	if reset, ok := this.model.(ModelReset); ok {
		if reset.Reset(this.Updater, this.Updater.last) {
			_ = this.Updater.Errorf(this.reload())
		}
	}
}

func (this *Collection) reload() error {
	this.dataset = nil
	this.statement.reload()
	return this.loading()
}

func (this *Collection) loading() error {
	if this.dataset == nil {
		this.dataset = dataset.NewColl()
	}
	if this.statement.loading() {
		_ = this.Updater.Errorf(this.model.Getter(this.Updater, this.dataset, nil))
		if this.Updater.Error == nil {
			this.statement.loader = true
		}
	}
	return this.Updater.Error
}

func (this *Collection) release() {
	this.statement.release()
	this.remove = nil
	if this.statement.GetRAMType() == RAMTypeNone {
		this.dataset = nil
		this.statement.loader = false //数据丢了加载态必须跟着丢，见 statement.loader
	} else {
		this.dataset.Release()
	}
}

func (this *Collection) unload() error {
	if this.dataset == nil {
		return nil
	}
	return this.save()
}

func (this *Collection) submit() (err error) {
	if err = this.Updater.WriteAble(); err != nil {
		return
	}
	this.statement.submit()
	if err = this.save(); err != nil && this.GetRAMType() != RAMTypeNone {
		logger.Alert("同步数据失败,等待下次同步:%v", err)
		err = nil
	}
	if len(this.remove) > 0 {
		this.dataset.Remove(this.remove...)
		this.remove = nil
	}
	return
}

func (this *Collection) verify() (err error) {
	if err = this.Updater.WriteAble(); err != nil {
		return
	}
	// 下标遍历(而非 range):Parse 中 overflow→Resolve 可能往本 handle 追加操作
	// (如超 IMax 的道具分解出的产物,与自己同模型/同集合),range 按初始长度迭代会漏掉这些新增 op,
	// 使其被 statement.verify() 直接搬进 cache 却未 Parse、最终不落库。len 每轮重取即可覆盖。
	for i := 0; i < len(this.statement.operator); i++ {
		if err = this.Parse(this.statement.operator[i]); err != nil {
			return
		}
	}
	this.statement.verify()
	return
}

// ===================== 类型特有公开方法 =====================

func (this *Collection) Add(id any, value any, field ...string) *operator.Operator {
	key := this.Field(field...)
	return this.operator(operator.TypesAdd, id, key, dataset.ParseInt64(value), nil)
}

func (this *Collection) Sub(id any, value any, field ...string) *operator.Operator {
	key := this.Field(field...)
	return this.operator(operator.TypesSub, id, key, dataset.ParseInt64(value), nil)
}
func (this *Collection) Delete(id any) *operator.Operator {
	return this.operator(operator.TypesDel, id, "", 0, nil)
}

func (this *Collection) Unset(id any, fields ...string) *operator.Operator {
	data := dataset.Update{}
	for _, f := range fields {
		data[f] = nil
	}
	return this.operator(operator.TypesUnset, id, "", 0, data)
}

// Set 设置 k= oid||iid
// Set(oid||iid,map[string]any)
// Set(oid||iid,key string,val any)
func (this *Collection) Set(id any, v ...any) *operator.Operator {
	var data dataset.Update
	switch len(v) {
	case 1:
		if data = dataset.ParseUpdate(v[0]); data == nil {
			this.Updater.Error = ErrArgsIllegal.Clone(id, v)
		}
	case 2:
		if field, ok := v[0].(string); ok {
			data = dataset.NewUpdate(field, v[1])
		} else {
			this.Updater.Error = ErrArgsIllegal.Clone(id, v)
		}
	default:
		this.Updater.Error = ErrArgsIllegal.Clone(id, v)
	}
	if this.Updater.Error != nil {
		return nil
	}
	return this.operator(operator.TypesSet, id, "", 0, data)
}

// New 使用全新的模型插入
func (this *Collection) New(v dataset.Model) (err error) {
	n := int64(1)
	if getter, ok := v.(dataset.ModelGet); ok {
		field := this.Field()
		if i, _ := getter.Get(field); i != nil {
			n = dataset.ParseInt64(i)
		}
	}
	op := operator.New(operator.TypesNew, "", n, []any{v})
	op.OID = v.GetOID()
	op.IID = v.GetIID()
	if err = this.mayChange(op); err != nil {
		op.Release()
		return this.Updater.Errorf(err)
	}
	this.statement.insert(op)
	return
}

// Len / Range / Cursor 是扫描:懒加载数据未整表加载,一律报错(Range 不迭代、Len 返回 0),
// 不静默给半份。Cursor 返回空数据集上的游标(非 nil 防调用方 nil panic,也不遍历到半份——
// 遍历里若有发信/推送/直连写库这类管线外副作用,请求后续失败也拦不住)
func (this *Collection) Len() int {
	if this.statement.lazyScan("Collection", "Len") {
		return 0
	}
	return this.dataset.Len()
}

func (this *Collection) Has(id any) (r bool) {
	if oid, err := this.GetOID(id); err == nil {
		r = this.dataset.Has(oid)
	} else {
		logger.Debug(err)
	}
	return
}

func (this *Collection) Range(h func(id string, doc *dataset.Document) bool) {
	if this.statement.lazyScan("Collection", "Range") {
		return
	}
	this.dataset.Range(h)
}

func (this *Collection) Cursor(key string) *dataset.Cursor {
	if this.statement.lazyScan("Collection", "Cursor") {
		return dataset.NewColl().Cursor(key)
	}
	return this.dataset.Cursor(key)
}

// Remove 从内存中移除，用于清理不常用数据，不会改变数据库
func (this *Collection) Remove(id ...string) {
	this.remove = append(this.remove, id...)
}

// Receive 把**已经在手上的**文档直接塞进内存，不查库、不写库 —— Remove 的反向操作。
//
// 用在"业务别处已经查出这批数据、或本次请求刚亲手插入过"的场合：不塞的话
// Select + Data 会照着 oid 把同一条再查一遍。
//
// ⚠️ 塞进来的必须是**库里真实存在**（或本次请求正在插入）的那条，且 oid 对得上 ——
// 凭空造一条塞进来，后续对它的 Add/Set 会生成一条指向不存在记录的更新。框架不校验。
// ⚠️ 只进内存、**不记脏、不落库**；要落库仍然走 New/Add/Set。
// ⚠️ 塞进来之后 Select 会认为它已在内存而跳过，也就是说**后续不会再从库里刷新它**。
func (this *Collection) Receive(oid string, data any) {
	this.dataset.Receive(oid, data)
}

func (this *Collection) Field(field ...string) string {
	if len(field) > 0 {
		return field[0]
	}
	if f, ok := this.model.(CollectionModelValueJSName); ok {
		return f.GetValueJSName()
	}
	return dataset.Fields.VAL
}

func (this *Collection) Schema() *schema.Schema {
	if this.schema == nil {
		this.schema = this.model.Schema()
	}
	return this.schema
}

// Monitors 数据集变更观察者注册表，注册/注销走返回值上的方法：
//
//	coll.Monitors().Set("items", &itemsIndexesMonitor{...})
func (this *Collection) Monitors() *dataset.Monitors {
	return this.dataset.Monitors()
}

// ITypeCollection 返回 ITypeCollection 以访问 New/Stacked/ObjectId 等方法
func (this *Collection) ITypeCollection(iid int32) ITypeCollection {
	it := this.IType(iid)
	if it == nil {
		return nil
	}
	r, _ := it.(ITypeCollection)
	return r
}

func (this *Collection) GetOID(key any) (oid string, err error) {
	if v, ok := key.(string); ok {
		return v, nil
	}
	iid := dataset.ParseInt32(key)
	it := this.ITypeCollection(iid)
	if it == nil {
		return "", fmt.Errorf("IType unknown:%v", iid)
	}
	if !it.Stacked(iid) {
		return "", ErrObjectIdEmpty.Clone(iid)
	}
	if oid = it.GetOID(this.Updater, iid); oid == "" {
		err = ErrUnableUseIIDOperation
	}
	return
}

func (this *Collection) Insert(op *operator.Operator, before ...bool) {
	this.format(op)
	this.statement.insert(op, before...)
}

func (this *Collection) Dataset() *dataset.Collection {
	return this.dataset
}

func (this *Collection) Document(key any) (r *dataset.Document) {
	if oid, err := this.GetOID(key); err == nil {
		r = this.dataset.Val(oid)
	} else {
		logger.Debug(err)
	}
	return
}

// ===================== 类型特有私有方法 =====================

func (this *Collection) val(id string) (r int64, ok bool) {
	var i *dataset.Document
	if i, ok = this.dataset.Get(id); ok {
		k := this.Field()
		r = i.GetInt64(k)
	}
	return
}

// operator 封装 Operator，k oid||iid
func (this *Collection) operator(t operator.Types, id any, k string, v int64, r any) *operator.Operator {
	if err := this.Updater.WriteAble(); err != nil {
		return nil
	}
	if v <= 0 && (t == operator.TypesAdd || t == operator.TypesSub) {
		return nil
	}

	op := operator.New(t, k, v, r)
	switch d := id.(type) {
	case string:
		op.OID = d
		iid, err := this.Updater.manage.Config.ParseId(this.Updater, op.OID)
		op.IID = iid
		_ = this.Updater.Errorf(err)
	default:
		op.IID = dataset.ParseInt32(id)
	}

	if this.Updater.Error != nil {
		op.Release()
		return nil
	}
	_ = this.Updater.Errorf(this.mayChange(op))
	if this.Updater.Error != nil {
		op.Release()
		return nil
	}
	this.format(op)
	this.statement.insert(op)
	return op
}

func (this *Collection) mayChange(op *operator.Operator) (err error) {
	it := this.ITypeCollection(op.IID)
	if it == nil {
		return ErrITypeNotExist.Clone(op.IID)
	}
	op.IType = it.ID()
	if listen, ok := it.(ITypeListener); ok {
		listen.Listener(this.Updater, op)
	}
	if op.OType == operator.TypesDrop || op.OType == operator.TypesResolve {
		return nil
	}
	if op.OID == "" && it.Stacked(op.IID) {
		op.OID = it.GetOID(this.Updater, op.IID)
	}
	if op.OID != "" {
		this.statement.Select(op.OID)
	}
	return
}

func (this *Collection) format(op *operator.Operator) {
	if op.OType != operator.TypesSet && op.OType != operator.TypesUnset {
		return
	}
	data := dataset.Update{}
	result, ok := op.Result.(dataset.Update)
	if !ok {
		_ = this.Updater.Errorf("operator.set return error name:%s  result:%v", this.name, op.Result)
		return
	}
	sch := this.Schema()
	if sch == nil {
		_ = this.Updater.Errorf("operator.set schema empty:%s", this.name)
		return
	}
	//统一成 json 名,与 Document.Field 同口径(理由见 Document.Name):op.Result 既是发
	//客户端的 payload,又经 dataset 进 dirty 落库;客户端那侧直通,落库那侧由 cosmo 的
	//Update.Transform 在边界换成 DBName。
	//
	//🔴 含 "." 的多级路径以前是原样透传的:JSName 只认单段,拼不回去。结果是「shelves.3」
	//这类 key 的根字段从不换名,调用方写错大小写也一路发到客户端,客户端按 json 名认字段、
	//当场把它当成不存在。现在 JSName 自己会逐段走查(字段段换名、map 键与下标原样保留),
	//这里不再需要分支。
	for k, v := range result {
		name, err := sch.JSName(k)
		if err != nil {
			_ = this.Updater.Errorf("operator.set field error,name:%s,field:%s,error:%v", this.name, k, err)
			return
		}
		data[name] = v
	}
	op.Result = data
}

// ===================== CollectionBulkWrite =====================

// CollectionBulkWrite 实现 dataset.CollectionWriter，把 dataset 的持久化动作转发到
// 共享 BulkWrite 与模型的 Setter。**Collection 与 Mount 共用这一个**。
//
// 为什么必须有这层适配、不能直接把 Updater.BulkWrite() 交给 dataset.Save：
//   - 两者不是一套接口 —— CollectionWriter 的 Delete/Insert 不带 model 参数（由适配器
//     绑定），还多一个 BulkWrite 没有的 Setter；
//   - Handle 自己也实现不了 CollectionWriter —— Collection.Delete(id any) /
//     Mount.Delete(id string) 与接口要求的 Delete(where ...any) 重名不同签，
//     一个类型上放不下。
type CollectionBulkWrite struct {
	coll *Collection
	// bulk 指定往哪个 BulkWrite 写。nil 时用 Updater 那份**共享**实例（常规路径）；
	// Mount.Submit 会传一份独立的进来，好让单表落库不捎带提交玩家数据。
	bulk BulkWrite
}

// newCollectionBulkWrite 不传 bulk 就用 Updater 的共享实例。
func newCollectionBulkWrite(coll *Collection, bulk ...BulkWrite) *CollectionBulkWrite {
	r := &CollectionBulkWrite{coll: coll}
	if len(bulk) > 0 {
		r.bulk = bulk[0]
	}
	return r
}

func (w *CollectionBulkWrite) write() BulkWrite {
	if w.bulk != nil {
		return w.bulk
	}
	return w.coll.Updater.BulkWrite()
}

func (w *CollectionBulkWrite) Delete(where ...any) {
	w.write().Delete(w.coll.model, where...)
}

func (w *CollectionBulkWrite) Insert(documents ...any) {
	w.write().Insert(w.coll.model, documents...)
}

func (w *CollectionBulkWrite) Setter(_id string, dirty dataset.Update, unset []string) error {
	if m, ok := w.coll.model.(CollectionWriter); ok {
		return m.Setter(w.coll.Updater, w.write(), _id, dirty, unset)
	}
	w.write().Update(w.coll.model, defaultUpdatePayload(dirty, unset), _id)
	return nil
}
