package upstream

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"time"

	"github.com/datahub/relay/internal/domain/model"
	"github.com/datahub/relay/internal/domain/port"
)

// swfp 契约层 (docs/税票分析接口文档.xlsx)：swfp 路由是首个有「明确下游返回值
// 文档」的路由——不再把聚合器的原始分段结果透传下游，而是按 xlsx 定义的两段结构
// （发票数据聚合 / 税务数据聚合）整理输出，且**只输出 xlsx 内定义的字段**（严格
// 白名单；xlsx 定义但上游缺失的字段输出空串）。唯一例外是源7 税友 sy：它提供的
// 维度整段原样透传 sy 原始 data，不做字段映射（见 sycontract.go）。
//
// 输出结构（result.range 反序列化后）：
//
//	{
//	  "发票数据聚合": { "nsrjbxx": {...}, "kphzxxList": [...], ... },
//	  "税务数据聚合": { "nsrjbxx": {...}, "sbsjList": [...], ... },
//	  "dataScope":    { "发票": true, "税务": false }
//	}
//
// 对下游**不暴露源数量与来源**：各上游数据在契约层内按别名暂存后扁平合并，
// nsrjbxx 合并为一个对象（先非空值优先），各 List 拼接为一个数组。响应里不得
// 出现 源N / sourceStatus / feeStandard——计费档位与逐源轨迹只落台账与
// upstream_call，下游凭 dataScope 判断实得维度。
//
// 计费判定 (001/999/002) 仍由寻源器 (sourcing.go) 完成，本层只改写 range 内容，
// 不触碰上游调用与归一逻辑。
type SwfpContract struct {
	inner port.UpstreamPort
}

// NewSwfpContract wraps the swfp Aggregator with the xlsx 契约映射层。
func NewSwfpContract(inner port.UpstreamPort) *SwfpContract {
	return &SwfpContract{inner: inner}
}

// swfpSourceAlias 把聚合段名 label 映射为**内部**源编号（寻源轨迹 / upstream_call /
// 成本对账）。对下游契约输出不再按此编号分组，见 flattenSegment。
var swfpSourceAlias = map[string]string{
	"invoice1": "源1", // 发票数据聚合-part1
	"invoice2": "源2", // 发票数据聚合-part2
	"tax1":     "源3", // 税务数据聚合-part1
	"tax2":     "源4", // 税务数据聚合-part2
	"sales":    "源5", // 销项数据（月度汇总，可选源）
	"ctax":     "源6", // 税票数据查询C（综合源：一次同时给发票+税务）
	"sy":       "源7", // 税友 sy（白名单源，包年接口，原样透传见 sycontract.go）
}

// SourceAlias 返回段名的内部脱敏编号；未登记的段名原样返回（兜底不丢数据）。
// 寻源器 (sourcing.go) 用它落逐源轨迹；契约层仅作内部暂存键，扁平化后不对下游输出。
func SourceAlias(label string) string {
	if a := swfpSourceAlias[label]; a != "" {
		return a
	}
	return label
}

// ---- xlsx 字段白名单（docs/税票分析接口文档.xlsx，逐字段核对）----

// nsrjbxx 纳税人基本信息（两个 sheet 相同）。
var swfpNsrjbxxFields = []string{
	"nsrsbh", "nsrmc", "hybmdl", "hymcdl", "cybm", "cymc", "yqjydz",
	"szdjsswjgdm", "szdjsswjgmc", "qydyckpsj", "sjjyys", "kyrq", "nsrzt",
	"zzsnsrlx", "nsrxypdnd", "nsrxypddj", "djzclxDm", "djzclxmc",
	"hybmxl", "hymcxl", "zjyckprq", "dqwkpts",
}

// sheet1 发票数据聚合的各列表 item 字段。
var swfpInvoiceLists = map[string][]string{
	"syhzxxList": {"ssyf", "nsrsbh", "kpqj", "xfnsrsbh", "xfmc", "xfsl",
		"ljkpcs", "ljkpjebhs", "ljse", "kpcszb", "kpjezb", "kpjepmbhs",
		"syqyhydm", "syqyhymc", "hpjebhs", "hpsl", "hpse", "fpjebhs", "fpsl", "fpse"},
	"xyhzxxList": {"ssyf", "nsrsbh", "kpqj", "gfnsrsbh", "gfnsrmc", "gfsl",
		"ljkpcs", "ljkpjebhs", "ljse", "kpcszb", "kpjezb", "kpjepmbhs",
		"xyqyhydm", "xyqyhymc", "hpjebhs", "hpsl", "hpse", "fpjebhs", "fpsl", "fpse"},
	"spxxList": {"ssyf", "nsrsbh", "hwhlwbm", "hwhlwmc", "sl", "spzsl",
		"spzje", "spzse", "gxfxdhwhlwbmzls", "sphlwzslzb", "sphlwzjezb", "jyjezbpm"},
	"khxsdqList": {"ssyf", "nsrsbh", "kpqj", "gfdjssl", "jycs", "jycszb",
		"kpjebhs", "jyjezb", "jyjepm", "gfdjssjjgdm", "gfdjsxzqydm", "gfdjsxzqymc", "ljse"},
	"kphzxxList": {"ssyf", "kpqj", "nsrsbh", "ljkpcs", "kpje", "ljse",
		"hpsl", "hpje", "hpse", "fpsl", "fpje", "fpse",
		"dzzgkpjejlp", "dzzgkpjehhfp", "dykptsqb", "dykptslp", "zjybkpsj", "dqlxwjyjlts"},
}

// sheet2 税务数据聚合的各列表 item 字段。
var swfpTaxLists = map[string][]string{
	"lrbxxList":   {"nsrsbh", "sbrq", "sssjq", "sssjz", "xmmc", "bnljje", "bys", "sqje", "mc", "zlbsxlmc"},
	"sbsjList":    {"nsrsbh", "sbrq", "sfzl", "sssjq", "sssjz", "qbxssr", "ysxssr", "ynse", "yjse", "ybtse", "jmse", "sbqx"},
	"zcfzbxxList": {"nsrsbh", "sbrq", "sssjq", "sssjz", "cwbblxdm", "zlbsxlmc", "ewbxh", "zcxmmc", "qmyezc", "ncyezc", "fzhsyzqyxmmc", "qmyeqy", "ncyeqy"},
	"zsbxxList":   {"nsrsbh", "sssjq", "sssjz", "jkjzrq", "jkfsrq", "jkzt", "zsxm", "skzl", "jsje", "sl", "sjje", "rkrq"},
}

// 源5 (销项数据) → xlsx 字段名映射。语义口径与 xlsx 定义不完全一致的字段照样映射，
// 差异在对外手册中按源标注（如源5 金额为不含税/剔废口径），见手册 3.1.5。
//
// salesInvoice (月度开票汇总) → kphzxxList。
var swfpSalesKphzMap = map[string]string{
	"ljkpcs":       "invoiceCntMonth",          // 累计开票次数（源5：剔废、红为负）
	"kpje":         "invoiceAmtMonth",          // 累计开票金额（源5：不含税、剔废）
	"ljse":         "taxAmtMonth",              // 累计税额（源5：剔废、红为负）
	"hpsl":         "redInvoiceCntMonth",       // 红票数量
	"hpje":         "redInvoiceAmtMonth",       // 红票金额（源5：不含税）
	"hpse":         "redTaxAmtMonth",           // 红票税额
	"fpsl":         "nullifiedInvoiceCntMonth", // 废票数量
	"fpje":         "nullifiedInvoiceAmtMonth", // 废票金额（源5：不含税）
	"fpse":         "nullTaxAmtMonth",          // 废票税额
	"dzzgkpjejlp":  "invoiceHighAmtMonth",      // 单张最高开票金额（仅蓝票）
	"dzzgkpjehhfp": "allInvoiceHighAmtMonth",   // 单张最高开票金额（含红废票）
	"dykptsqb":     "invoiceDayMonth",          // 当月开票天数（含红废票）
	"dykptslp":     "blueInvoiceDayMonth",      // 当月开票天数（仅蓝票）
	"dqlxwjyjlts":  "noTradeRcordDay",          // 当前连续无交易记录天数
}

// monthlyDownstreamInfo (月度下游企业, 购方 Top3) → xyhzxxList。
var swfpSalesXyhzMap = map[string]string{
	"gfnsrsbh":  "buyerTaxpayerIdNum",
	"gfnsrmc":   "buyerName",
	"ljkpcs":    "invoiceCntMonth",
	"ljkpjebhs": "tradeAmtMonth",       // 累计开票金额（不含税）
	"ljse":      "taxAmtMonth",         // 累计税额
	"kpcszb":    "invoiceCntPctMonth",  // 开票次数占比（源5：3 位小数）
	"kpjezb":    "tradeAmtPctMonth",    // 开票金额占比（源5：3 位小数）
	"kpjepmbhs": "tradeAmtRankMonth",   // 开票金额排名（源5：仅 Top3）
	"hpjebhs":   "redInvoiceAmtMonth",
	"hpsl":      "redInvoiceCntMonth",
	"hpse":      "redTaxAmtMonth",
	"fpjebhs":   "nullifiedInvoiceAmtMonth",
	"fpsl":      "nullifiedInvoiceCntMonth",
	"fpse":      "nullTaxAmtMonth",
}

// 源6 (税票数据查询C) 的 data 段名 → xlsx 契约字段名 (docs/【税票数据查询c】接口
// 文档.docx 表1 逐段核对)。该源与 xlsx 用的是同一套字段命名，段名只差 List 后缀，
// 故段内字段无需逐个改名，仍按 xlsx 白名单过滤、缺失补空。
var swfpCTaxInvoiceSections = map[string]string{
	"kphzxx": "kphzxxList", // 表4  开票汇总信息
	"spxx":   "spxxList",   // 表6  商品信息
	"xyhzxx": "xyhzxxList", // 表11 下游汇总信息
	"khxsdq": "khxsdqList", // 表12 客户销售地区
	"syhzxx": "syhzxxList", // 表13 上游汇总信息
}

// 税务段同理；lrbxx/zcfzbxx 在该源里多一层嵌套 data 数组，需与父级拍平，见 ctaxRows。
var swfpCTaxTaxSections = map[string]string{
	"sbsj":    "sbsjList",    // 表2  申报数据
	"zsbxx":   "zsbxxList",   // 表3  征收信息
	"lrbxx":   "lrbxxList",   // 表7  利润表（父级）+ 表8 项目行（嵌套 data）
	"zcfzbxx": "zcfzbxxList", // 表9  资产负债表（父级）+ 表10 项目行（嵌套 data）
}

// salesFieldAliases 收录源5 文档 (销项数据接口文档V1.0.docx) 自相矛盾的字段拼写：
// 报文示例与字段表对同一字段给了两种写法，上游实际用哪种未经联调确认，两种都认。
// key = 报文示例的写法（映射表里用的），value = 字段表的写法。
var salesFieldAliases = map[string]string{
	"invoiceDayMonth":    "invoceDayMonth",     // §4.1 字段表少一个 i
	"buyerTaxpayerIdNum": "buyerTaxPayerIdNum", // §4.2 字段表 P 大写
}

// salesValue 取源5 条目的字段值，字段缺失时再试文档给出的另一种拼写。
func salesValue(m map[string]any, field string) (any, bool) {
	if v, ok := m[field]; ok {
		return v, true
	}
	if alt, ok := salesFieldAliases[field]; ok {
		if v, ok := m[alt]; ok {
			return v, true
		}
	}
	return nil, false
}

// Query delegates to the aggregator then rewrites range into the xlsx 契约结构。
func (c *SwfpContract) Query(ctx context.Context, req *model.UpstreamRequest) (*model.UpstreamResult, error) {
	res, err := c.inner.Query(ctx, req)
	if err != nil || res == nil {
		return res, err
	}
	// 只有携带分段结果的 001/002 需要改写；999 查无 range 恒空，原样透出。
	if (res.Code != "001" && res.Code != "002") || res.Range == "" {
		return res, nil
	}
	mapped, mErr := mapSwfpRange(res.Range, req.CreditCode, res.Got)
	if mErr != nil {
		// 契约映射失败属我方内部错误：不改判定结论，保底透出原始分段（好过丢数据），
		// 并在错误里留痕（该情况仅在聚合器输出结构异常时出现）。
		return res, fmt.Errorf("swfp 契约映射失败: %w", mErr)
	}
	out := *res
	out.Range = mapped
	out.RawRange = res.Range
	return &out, nil
}

// Requery passes through (聚合器多源复查逻辑不变)。
func (c *SwfpContract) Requery(ctx context.Context, reqid string) (*model.RequeryResult, error) {
	return c.inner.Requery(ctx, reqid)
}

// mapSwfpRange 把寻源器的分段 JSON ({label:{status,data,error}}) 改写为 xlsx 契约
// 结构。creditCode 用于补齐源5 条目里的 nsrsbh (纳税人识别号 = 查询主体)；got 是
// 本次实际查得的维度，据此向下游明示 dataScope（实得维度；收费档位只落台账，
// 不对下游输出）。
func mapSwfpRange(rangeJSON, creditCode string, got model.DimSet) (string, error) {
	var sections map[string]aggSection
	dec := json.NewDecoder(bytes.NewReader([]byte(rangeJSON)))
	if err := dec.Decode(&sections); err != nil {
		return "", fmt.Errorf("解析聚合分段: %w", err)
	}

	invoice := newSwfpSegment(append([]string{"nsrjbxx"}, keysOf(swfpInvoiceLists)...))
	tax := newSwfpSegment(append([]string{"nsrjbxx"}, keysOf(swfpTaxLists)...))

	var syData json.RawMessage
	var others model.DimSet
	for label, sec := range sections {
		alias := SourceAlias(label)
		if sec.Status != model.CallOK || len(sec.Data) == 0 {
			continue
		}
		switch label {
		case "sy":
			syData = sec.Data
			continue
		case "invoice1", "invoice2", "sales":
			others.Invoice = true
		case "tax1", "tax2":
			others.Tax = true
		case "ctax":
			others = others.Union(ctaxGot(sec.Data))
		}
		data, err := decodeNumberMap(sec.Data)
		if err != nil {
			return "", fmt.Errorf("解析 %s 段明细: %w", label, err)
		}
		switch label {
		case "invoice1", "invoice2":
			fillEntSection(invoice, alias, data, "nsrfpxx", swfpInvoiceLists)
		case "tax1", "tax2":
			fillEntSection(tax, alias, data, "nsrswxx", swfpTaxLists)
		case "sales":
			fillSalesSection(invoice, alias, data, creditCode)
		case "ctax":
			fillCTaxSection(invoice, tax, alias, data)
		default:
			// 未知段：无契约映射依据，不透数据（严格白名单）。
		}
	}

	var invoiceOut, taxOut any = flattenSegment(invoice), flattenSegment(tax)
	if syData != nil {
		syInv, syTax, err := syRawSegments(syData, syDims(syData, got, others))
		if err != nil {
			return "", fmt.Errorf("解析 sy 段明细: %w", err)
		}
		if syInv != nil {
			invoiceOut = syInv
		}
		if syTax != nil {
			taxOut = syTax
		}
	}

	out := map[string]any{
		"发票数据聚合": invoiceOut,
		"税务数据聚合": taxOut,
		"dataScope": map[string]bool{
			"发票": got.Invoice,
			"税务": got.Tax,
		},
	}
	buf, err := json.Marshal(out)
	if err != nil {
		return "", err
	}
	return string(buf), nil
}

// newSwfpSegment 预置一个内部暂存段：每个 xlsx 顶层字段是 alias→数据 的分组对象，
// 填完后再由 flattenSegment 压平成对下游形状（对象或数组）。
func newSwfpSegment(fields []string) map[string]map[string]any {
	seg := make(map[string]map[string]any, len(fields))
	for _, f := range fields {
		seg[f] = map[string]any{}
	}
	return seg
}

// flattenSegment 去掉内部源别名层：nsrjbxx 合并为一个对象（先非空值优先，同口径
// 的 part1/part2 互补字段可拼全）；各 List 按别名排序后拼接为一个数组。空字段
// 恒为 {} / []，保证下游拿到确定形状且看不到源数量。
func flattenSegment(seg map[string]map[string]any) map[string]any {
	out := make(map[string]any, len(seg))
	for field, byAlias := range seg {
		aliases := make([]string, 0, len(byAlias))
		for a := range byAlias {
			aliases = append(aliases, a)
		}
		sort.Strings(aliases)

		if field == "nsrjbxx" {
			merged := map[string]string{}
			for _, a := range aliases {
				row, ok := byAlias[a].(map[string]string)
				if !ok {
					continue
				}
				for k, v := range row {
					if cur, exists := merged[k]; !exists || cur == "" {
						merged[k] = v
					}
				}
			}
			out[field] = merged
			continue
		}

		rows := make([]map[string]string, 0)
		for _, a := range aliases {
			switch v := byAlias[a].(type) {
			case []map[string]string:
				rows = append(rows, v...)
			}
		}
		out[field] = rows
	}
	return out
}

func keysOf(m map[string][]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// fillEntSection 把一个证通子源 (发票/税务聚合) 的明细写进契约段：nsrjbxx 对象 +
// wrapper (nsrfpxx/nsrswxx) 下的各列表，全部按 xlsx 白名单过滤、缺失字段补空串。
func fillEntSection(seg map[string]map[string]any, alias string, data map[string]any, wrapper string, lists map[string][]string) {
	if jb, ok := data["nsrjbxx"].(map[string]any); ok {
		seg["nsrjbxx"][alias] = pickFields(jb, swfpNsrjbxxFields)
	}
	inner, _ := data[wrapper].(map[string]any)
	for listName, fields := range lists {
		items, ok := inner[listName].([]any)
		if !ok {
			continue
		}
		outItems := make([]map[string]string, 0, len(items))
		for _, it := range items {
			m, ok := it.(map[string]any)
			if !ok {
				continue
			}
			outItems = append(outItems, pickFields(m, fields))
		}
		seg[listName][alias] = outItems
	}
}

// fillSalesSection 把源5 (销项数据月度汇总) 映射进发票数据聚合段：
// salesInvoice → kphzxxList、monthlyDownstreamInfo → xyhzxxList。字段名转为 xlsx
// 契约名，日期/月份统一为 xlsx 格式；xlsx 定义而源5 未提供的字段输出空串。
// summaryIndicators 等 xlsx 之外的内容一律不透出。
func fillSalesSection(seg map[string]map[string]any, alias string, data map[string]any, creditCode string) {
	if items, ok := data["salesInvoice"].([]any); ok {
		out := make([]map[string]string, 0, len(items))
		for _, it := range items {
			m, ok := it.(map[string]any)
			if !ok {
				continue
			}
			row := emptyRow(swfpInvoiceLists["kphzxxList"])
			month := salesMonth(str(m["belongMonth"]))
			row["ssyf"] = month
			row["kpqj"] = monthLastDay(month)
			row["nsrsbh"] = creditCode
			for xlsxField, salesField := range swfpSalesKphzMap {
				if v, ok := salesValue(m, salesField); ok {
					row[xlsxField] = str(v)
				}
			}
			row["zjybkpsj"] = salesDate(str(m["latestInvoiceDate"]))
			out = append(out, row)
		}
		seg["kphzxxList"][alias] = out
	}
	if items, ok := data["monthlyDownstreamInfo"].([]any); ok {
		out := make([]map[string]string, 0, len(items))
		for _, it := range items {
			m, ok := it.(map[string]any)
			if !ok {
				continue
			}
			row := emptyRow(swfpInvoiceLists["xyhzxxList"])
			month := salesMonth(str(m["belongMonth"]))
			row["ssyf"] = month
			row["kpqj"] = monthLastDay(month)
			row["nsrsbh"] = creditCode
			for xlsxField, salesField := range swfpSalesXyhzMap {
				if v, ok := salesValue(m, salesField); ok {
					row[xlsxField] = str(v)
				}
			}
			out = append(out, row)
		}
		seg["xyhzxxList"][alias] = out
	}
}

// fillCTaxSection 把源6 (税票数据查询C) 的明细分写进两个契约段：该源是综合源，
// data 里同时可能带发票段 (表4/6/11/12/13) 与税务段 (表2/3/7/9)。
//
// nsrjbxx 只写进本源本次真正贡献了业务段的那个维度里：请求 dataType=invoice 时
// 不把纳税人基本信息塞进税务段，免得下游看见税务段有数据、却发现 dataScope 里
// 税务为 false。两维都没有业务段（只回了基本信息）时两段都给，不丢数据。
func fillCTaxSection(invoice, tax map[string]map[string]any, alias string, data map[string]any) {
	invFilled := false
	for section, listName := range swfpCTaxInvoiceSections {
		rows := ctaxRows(data[section], swfpInvoiceLists[listName])
		if rows == nil {
			continue
		}
		invoice[listName][alias] = rows
		invFilled = invFilled || len(rows) > 0
	}
	taxFilled := false
	for section, listName := range swfpCTaxTaxSections {
		rows := ctaxRows(data[section], swfpTaxLists[listName])
		if rows == nil {
			continue
		}
		tax[listName][alias] = rows
		taxFilled = taxFilled || len(rows) > 0
	}

	jb, ok := data["nsrjbxx"].(map[string]any)
	if !ok {
		return
	}
	row := pickFields(jb, swfpNsrjbxxFields)
	if invFilled || !taxFilled {
		invoice["nsrjbxx"][alias] = row
	}
	if taxFilled || !invFilled {
		tax["nsrjbxx"][alias] = row
	}
}

// ctaxRows 把源6 的一个业务段转成契约条目列表（按 xlsx 白名单过滤、缺失补空）。
// 利润表/资产负债表 (表7/表9) 的条目内还有一层 data 数组装项目行 (表8/表10)，而
// xlsx 的 lrbxxList/zcfzbxxList 是**拍平的一维列表**：父级的报送期间等字段 + 项目
// 行字段同在一条里，故这里按 父级 × 项目行 展开。段缺失返回 nil（不在契约里出键）。
func ctaxRows(section any, fields []string) []map[string]string {
	items, ok := section.([]any)
	if !ok {
		return nil
	}
	out := make([]map[string]string, 0, len(items))
	for _, it := range items {
		parent, ok := it.(map[string]any)
		if !ok {
			continue
		}
		nested, _ := parent["data"].([]any)
		if len(nested) == 0 {
			out = append(out, pickFields(parent, fields))
			continue
		}
		for _, n := range nested {
			child, ok := n.(map[string]any)
			if !ok {
				continue
			}
			out = append(out, pickFields(flattenCTaxRow(parent, child), fields))
		}
	}
	return out
}

// flattenCTaxRow 合并父级与嵌套项目行；父级的 data 节点本身不是契约字段，丢弃。
// 同名字段以项目行为准（父级只带报送期间/报表类型这类表头字段）。
func flattenCTaxRow(parent, child map[string]any) map[string]any {
	merged := make(map[string]any, len(parent)+len(child))
	for k, v := range parent {
		if k == "data" {
			continue
		}
		merged[k] = v
	}
	for k, v := range child {
		merged[k] = v
	}
	return merged
}

// pickFields 按白名单抽取字段并全部转为字符串；缺失字段输出空串（Q6 口径）。
func pickFields(m map[string]any, fields []string) map[string]string {
	out := make(map[string]string, len(fields))
	for _, f := range fields {
		if v, ok := m[f]; ok {
			out[f] = str(v)
		} else {
			out[f] = ""
		}
	}
	return out
}

// emptyRow 预置一条全空的契约条目（xlsx 全字段，值空串）。
func emptyRow(fields []string) map[string]string {
	out := make(map[string]string, len(fields))
	for _, f := range fields {
		out[f] = ""
	}
	return out
}

// decodeNumberMap 用 json.Number 解析对象（金额最长 22 位整数，不能走 float64）。
func decodeNumberMap(raw json.RawMessage) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		return nil, err
	}
	return m, nil
}

// str 把任意 JSON 标量转成字符串（对齐 xlsx 全 string 类型）；nil → 空串。
func str(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case json.Number:
		return x.String()
	case bool:
		if x {
			return "true"
		}
		return "false"
	default:
		b, err := json.Marshal(x)
		if err != nil {
			return ""
		}
		return string(b)
	}
}

// salesMonth 把源5 的所属月份 (yyyyMM) 归一为 xlsx 的 yyyy-MM；已带连字符或无法
// 识别时原样返回。
func salesMonth(s string) string {
	if len(s) == 6 {
		if _, err := time.Parse("200601", s); err == nil {
			return s[:4] + "-" + s[4:]
		}
	}
	return s
}

// salesDate 把源5 的日期 (yyyyMMdd) 归一为 xlsx 的 yyyy-MM-dd；无法识别时原样返回。
func salesDate(s string) string {
	if len(s) == 8 {
		if _, err := time.Parse("20060102", s); err == nil {
			return s[:4] + "-" + s[4:6] + "-" + s[6:]
		}
	}
	return s
}

// monthLastDay 计算 yyyy-MM 的当月最后一天 (yyyy-MM-dd，xlsx kpqj 口径，闰年安全)。
func monthLastDay(month string) string {
	t, err := time.Parse("2006-01", month)
	if err != nil {
		return ""
	}
	return t.AddDate(0, 1, -1).Format("2006-01-02")
}
