package upstream

import (
	"encoding/json"

	"github.com/datahub/relay/internal/domain/model"
)

// 源7 (税友 sy，【税票数据查询-包年】接口文档) 对下游**原样透传**：不改字段名、
// 不转类型、不按 xlsx 白名单裁剪。sy 提供的维度，其契约段（发票数据聚合 /
// 税务数据聚合）整段就是 sy 原始 data；其余维度仍由别的源按 xlsx 契约输出。
//
// 两维都由 sy 提供时，按业务段归属切成两份：发票段不带税务业务段，税务段不带发票
// 业务段；公共字段（success/nsrsbh/qyxxList 等）两段都带。

// syRawSegments 按维度切出 sy 原始 data。返回 nil 表示该维度不由 sy 提供。
func syRawSegments(data json.RawMessage, dims model.DimSet) (invoice, tax map[string]json.RawMessage, err error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, nil, err
	}
	without := func(drop []string) map[string]json.RawMessage {
		out := make(map[string]json.RawMessage, len(m))
		for k, v := range m {
			out[k] = v
		}
		for _, k := range drop {
			delete(out, k)
		}
		return out
	}
	if dims.Invoice {
		invoice = without(syTaxSections)
	}
	if dims.Tax {
		tax = without(syInvoiceSections)
	}
	return invoice, tax, nil
}

// syDims 判定 sy 本次提供了哪些维度：data 已由 syPrune 删掉未请求维度的业务段，
// 故以业务段是否存在为准；两维的段都缺（只回了企业基本信息）时，取本次实得维度中
// 未由其他源提供的部分。
func syDims(data json.RawMessage, got, others model.DimSet) model.DimSet {
	var m map[string]json.RawMessage
	_ = json.Unmarshal(data, &m)
	has := func(names []string) bool {
		for _, n := range names {
			if _, ok := m[n]; ok {
				return true
			}
		}
		return false
	}
	d := model.DimSet{Invoice: has(syInvoiceSections), Tax: has(syTaxSections)}
	if d.Empty() {
		d = model.DimSet{Invoice: got.Invoice && !others.Invoice, Tax: got.Tax && !others.Tax}
	}
	return d
}
