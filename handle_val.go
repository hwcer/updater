package updater

import (
	"encoding/json"

	"github.com/hwcer/logger"
	"github.com/hwcer/updater/dataset"
	"github.com/hwcer/updater/operator"
)

// ValuesModel 数字型键值对模型接口
// 可选实现 ModelIMax / ModelIType 覆盖全局 Config 的上限与类型查询
type ValuesModel interface {
	Getter(u *Updater, data *dataset.Values, keys []int32) error
	Setter(u *Updater, bulkWrite BulkWrite, dirty dataset.Data, unset []int32) error
}

// Values 数字型键值对
type Values struct {
	statement
	name    string
	model   ValuesModel
	dataset *dataset.Values
}

func NewValues(u *Updater, m *Model) Handle {
	r := &Values{}
	r.name = m.name
	r.model = m.model.(ValuesModel)
	r.statement = *newStatement(u, m, r.Has)
	return r
}

// ===================== Handle 接口公开方法 =====================

func (this *Values) Get(k any) any {
	return this.dataset.Val(dataset.ParseInt32(k))
}
func (this *Values) Val(k any) (r int64) {
	return this.dataset.Val(dataset.ParseInt32(k))
}

func (this *Values) Data() (err error) {
	if this.Updater.Error != nil {
		return this.Updater.Error
	}
	if len(this.keys) == 0 {
		return nil
	}
	keys := this.keys.ToInt32()
	if err = this.model.Getter(this.statement.Updater, this.dataset, keys); err == nil {
		this.statement.date()
	}
	return
}

// Count 按 iid 汇总的持有总量
// 数值型一个 iid 只有一个数值、不存在多文档,故与 Val 等价,不需要扫描
func (this *Values) Count(iid int32) int64 {
	return this.Val(iid)
}

func (this *Values) IMax(iid int32) int64 {
	return this.Updater.manage.IMax(this.model, iid)
}

func (this *Values) IType(iid int32) IType {
	return this.Updater.manage.IType(this.model, iid)
}

// Select 指定需要从数据库更新的字段
func (this *Values) Select(keys ...any) {
	if this.GetRAMType() == RAMTypeAlways {
		return
	}
	for _, k := range keys {
		if iid, ok := dataset.TryParseInt32(k); ok {
			this.statement.Select(iid)
		}
	}
}

func (this *Values) Parser() Parser {
	return ParserTypeValues
}

// ===================== Handle 接口私有方法 =====================

func (this *Values) increase(k int32, v int64) {
	this.operator(operator.TypesAdd, k, v)
}
func (this *Values) decrease(k int32, v int64) {
	this.operator(operator.TypesSub, k, v)
}

func (this *Values) save() (err error) {
	bw := this.Updater.BulkWrite()
	if bw == nil {
		return ErrBulkWriteNotInitialize
	}
	dirty, unsets := this.dataset.Save()
	if len(dirty) > 0 || len(unsets) > 0 {
		if err = this.model.Setter(this.Updater, bw, dirty, unsets); err != nil {
			ds, _ := json.Marshal(dirty)
			logger.Alert("database save error,uid:%s,Values:%s\nOperation:%s\nerror:%s", this.Updater.Id(), this.name, ds, err.Error())
			//落库失败:回填脏标记,"失败等待下次同步"才有数据可重发
			this.dataset.Restore(dirty, unsets)
		}
	}
	return
}

func (this *Values) reset() {
	this.statement.reset()
	if this.dataset == nil {
		this.dataset = dataset.NewValues()
	}
	if reset, ok := this.model.(ModelReset); ok {
		if reset.Reset(this.Updater, this.Updater.last) {
			this.Updater.Errorf(this.reload())
		}
	}
}

func (this *Values) reload() error {
	this.dataset = nil
	this.statement.reload()
	return this.loading()
}

func (this *Values) loading() error {
	if this.dataset == nil {
		this.dataset = dataset.NewValues()
	}
	if this.statement.loading() {
		this.Updater.Errorf(this.model.Getter(this.Updater, this.dataset, nil))
		if this.Updater.Error == nil {
			this.statement.loader = true
		}
	}
	//Error 字段已是 error 接口,零值即纯 nil,直接返回即可(无 typed-nil 装箱问题)
	return this.Updater.Error
}

func (this *Values) release() {
	this.statement.release()
	if this.statement.GetRAMType() == RAMTypeNone {
		this.dataset = nil
		this.statement.loader = false //数据丢了加载态必须跟着丢，见 statement.loader
	} else {
		this.dataset.Release()
	}
}

func (this *Values) unload() error {
	if this.dataset == nil {
		return nil
	}
	return this.save()
}

func (this *Values) submit() (err error) {
	if err = this.Updater.WriteAble(); err != nil {
		return
	}
	this.statement.submit()
	if err = this.save(); err != nil && this.GetRAMType() != RAMTypeNone {
		logger.Alert("数据库[%v]同步数据错误,等待下次同步:%v", this.name, err)
		err = nil
	}
	return
}

func (this *Values) verify() (err error) {
	if err = this.Updater.WriteAble(); err != nil {
		return
	}
	// 下标遍历(而非 range):Parse 中 overflow→Resolve 可能往本 handle 追加操作(与自己同模型),
	// range 按初始长度迭代会漏掉,使其被 statement.verify() 搬进 cache 却未 Parse、最终不落库。见 handle_coll.go。
	for i := 0; i < len(this.statement.operator); i++ {
		if err = this.Parse(this.statement.operator[i]); err != nil {
			return
		}
	}
	this.statement.verify()
	return
}

// ===================== 类型特有公开方法 =====================

func (this *Values) Add(k int32, v any) *operator.Operator {
	return this.operator(operator.TypesAdd, k, dataset.ParseInt64(v))
}

func (this *Values) Sub(k int32, v any) *operator.Operator {
	return this.operator(operator.TypesSub, k, dataset.ParseInt64(v))
}

func (this *Values) Set(k int32, v any) *operator.Operator {
	return this.operator(operator.TypesSet, k, dataset.ParseInt64(v))
}

func (this *Values) Unset(k int32) *operator.Operator {
	return this.operator(operator.TypesUnset, k, 0)
}

// Len / All / Range 是扫描:懒加载数据未整表加载,一律报错并返回空,不静默给半份
func (this *Values) Len() int {
	if this.statement.lazyScan("Values", "Len") {
		return 0
	}
	return this.dataset.Len()
}
func (this *Values) Has(k any) bool {
	return this.dataset.Has(dataset.ParseInt32(k))
}

func (this *Values) All() dataset.Data {
	if this.statement.lazyScan("Values", "All") {
		return nil
	}
	return this.dataset.All()
}

func (this *Values) Range(f func(int32, int64) bool) {
	if this.statement.lazyScan("Values", "Range") {
		return
	}
	this.dataset.Range(f)
}

func (this *Values) Insert(op *operator.Operator, before ...bool) {
	this.statement.insert(op, before...)
}

// ===================== 类型特有私有方法 =====================

func (this *Values) operator(t operator.Types, k int32, v int64) *operator.Operator {
	if err := this.Updater.WriteAble(); err != nil {
		return nil
	}
	if v <= 0 && (t == operator.TypesAdd || t == operator.TypesSub) {
		return nil
	}
	op := operator.New(t, "", v, nil)
	op.IID = k
	this.statement.Select(k)
	it := this.IType(op.IID)
	if it == nil {
		logger.Debug("IType not exist:%v", op.IID)
		op.Release()
		return nil
	}
	op.IType = it.ID()
	if listen, ok := it.(ITypeListener); ok {
		listen.Listener(this.Updater, op)
	}
	this.statement.insert(op)
	return op
}
