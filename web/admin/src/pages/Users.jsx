import React, { useEffect, useState } from 'react'
import { api } from '../api.js'

const emptyForm = { name: '', mobile: '' }

function maskMobile(m) {
  if (!m) return '-'
  const s = String(m)
  if (s.length <= 7) return s[0] + '*'.repeat(Math.max(s.length - 1, 0))
  return s.slice(0, 3) + '****' + s.slice(-4)
}

function fmtDate(v) {
  if (!v) return '-'
  const d = new Date(v)
  if (isNaN(d.getTime()) || d.getFullYear() < 1971) return '-'
  return d.toLocaleString()
}

// yuan 把「分」显示为元；0 表示该档未单独定价，走全局缺省费率。
function yuan(v) {
  if (!v) return '缺省'
  return (v / 100).toFixed(2)
}

// dimLabel 显示客户已开通的接口；两项都开即开通票税。
function dimLabel(u) {
  if (u.allowInvoice && u.allowTax) return '发票+税务'
  if (u.allowInvoice) return '仅发票'
  if (u.allowTax) return '仅税务'
  return '未开通'
}

// rateInput 把输入的「元」换算回分（整数），空值/非法值按 0（走全局缺省）处理。
function rateInput(v) {
  const n = Number(v)
  if (!isFinite(n) || n <= 0) return 0
  return Math.round(n * 100)
}

export default function Users() {
  const [users, setUsers] = useState([])
  const [err, setErr] = useState('')
  const [form, setForm] = useState(emptyForm)
  const [secret, setSecret] = useState(null)
  const [editing, setEditing] = useState(null)
  const [query, setQuery] = useState('')
  // 白名单模式开关：仅在开启时读取/展示「解除白名单限制」列与过滤器。
  const [allowlistEnabled, setAllowlistEnabled] = useState(false)
  // 过滤：all 全部 / exempt 已解除限制 / restricted 受限制。
  const [exemptFilter, setExemptFilter] = useState('all')

  const load = async (q) => {
    setErr('')
    try {
      const { users } = await api.listUsers(q !== undefined ? q : query)
      setUsers(users || [])
    } catch (e) {
      setErr(e.message)
    }
  }

  useEffect(() => {
    load('')
    // 读取全局上游白名单开关，决定是否展示「解除白名单限制」相关 UI。
    api
      .getUpstreamAllowlist()
      .then((v) => setAllowlistEnabled(!!(v && v.enabled)))
      .catch(() => setAllowlistEnabled(false))
  }, [])

  // toggleExempt 即时保存某客户的「解除白名单限制」开关（勾选 = 解除，取消 = 受限）。
  const toggleExempt = async (u, checked) => {
    setErr('')
    // 乐观更新，失败再回滚并提示。
    setUsers((prev) =>
      prev.map((x) => (x.licenseId === u.licenseId ? { ...x, allowlistExempt: checked } : x))
    )
    try {
      await api.updateUser(u.licenseId, { allowlistExempt: checked })
    } catch (e) {
      setErr(e.message)
      setUsers((prev) =>
        prev.map((x) => (x.licenseId === u.licenseId ? { ...x, allowlistExempt: !checked } : x))
      )
    }
  }

  // toggleSyPrivileged 即时保存某客户的「税友特权」开关（与白名单相互独立）。
  const toggleSyPrivileged = async (u, checked) => {
    setErr('')
    setUsers((prev) =>
      prev.map((x) => (x.licenseId === u.licenseId ? { ...x, syPrivileged: checked } : x))
    )
    try {
      await api.updateUser(u.licenseId, { syPrivileged: checked })
    } catch (e) {
      setErr(e.message)
      setUsers((prev) =>
        prev.map((x) => (x.licenseId === u.licenseId ? { ...x, syPrivileged: !checked } : x))
      )
    }
  }

  // visibleUsers 应用白名单过滤（非白名单模式下不过滤，也不读该字段）。
  const visibleUsers =
    !allowlistEnabled || exemptFilter === 'all'
      ? users
      : users.filter((u) =>
          exemptFilter === 'exempt' ? !!u.allowlistExempt : !u.allowlistExempt
        )

  const search = (e) => {
    e.preventDefault()
    load(query)
  }

  const resetSearch = () => {
    setQuery('')
    load('')
  }

  const create = async (e) => {
    e.preventDefault()
    setErr('')
    try {
      const res = await api.createUser({ name: form.name, mobile: form.mobile })
      setForm(emptyForm)
      setSecret({ appKey: res.user.appKey, secret: res.secret, title: '新用户已创建' })
      load()
    } catch (e) {
      setErr(e.message)
    }
  }

  const saveEdit = async () => {
    setErr('')
    try {
      await api.updateUser(editing.licenseId, {
        status: editing.status,
        mobile: editing.mobile || '',
        allowInvoice: !!editing.allowInvoice,
        allowTax: !!editing.allowTax,
        rates: {
          bothFen: rateInput(editing.rateBoth),
          invoiceFen: rateInput(editing.rateInvoice),
          taxFen: rateInput(editing.rateTax),
        },
      })
      setEditing(null)
      load()
    } catch (e) {
      setErr(e.message)
    }
  }

  const remove = async (u) => {
    if (!confirm(`确认删除用户 ${u.appKey}（${u.name || '-'}）？`)) return
    setErr('')
    try {
      await api.deleteUser(u.licenseId)
      load()
    } catch (e) {
      setErr(e.message)
    }
  }

  const rotate = async (u) => {
    if (!confirm(`确认为 ${u.appKey} 轮换 secret？旧 secret 立即失效。`)) return
    setErr('')
    try {
      const { secret } = await api.rotateSecret(u.licenseId)
      setSecret({ appKey: u.appKey, secret, title: 'secret 已轮换' })
      load()
    } catch (e) {
      setErr(e.message)
    }
  }

  return (
    <>
      <div className="card">
        <h2>新建用户（SWFP 路由）</h2>
        <p className="muted">此处创建的用户及其 license（appKey / secret）仅可调用 SWFP 路由。</p>
        <form className="form-grid" onSubmit={create}>
          <div>
            <label>名称/备注</label>
            <input value={form.name} onChange={(e) => setForm({ ...form, name: e.target.value })} />
          </div>
          <div>
            <label>手机号</label>
            <input value={form.mobile} onChange={(e) => setForm({ ...form, mobile: e.target.value })} placeholder="13800001234" />
          </div>
          <div>
            <button className="btn" type="submit">创建并生成密钥</button>
          </div>
        </form>
      </div>

      {err && <div className="error">{err}</div>}

      <div className="card">
        <h2>SWFP 用户列表（{visibleUsers.length}）</h2>
        <form className="toolbar" onSubmit={search}>
          <div>
            <label>检索（uuid / 名称 / 手机号）</label>
            <input value={query} onChange={(e) => setQuery(e.target.value)} placeholder="输入关键字" />
          </div>
          {allowlistEnabled && (
            <div>
              <label>白名单过滤</label>
              <select value={exemptFilter} onChange={(e) => setExemptFilter(e.target.value)}>
                <option value="all">全部用户</option>
                <option value="exempt">已解除白名单限制</option>
                <option value="restricted">受白名单限制</option>
              </select>
            </div>
          )}
          <div>
            <button className="btn" type="submit">查询</button>
          </div>
          <div>
            <button className="btn ghost" type="button" onClick={resetSearch}>重置</button>
          </div>
        </form>
        <div style={{ overflowX: 'auto' }}>
          <table>
            <thead>
              <tr>
                <th>uuid</th><th>名称</th><th>手机号</th><th>状态</th><th>开通接口</th>
                {allowlistEnabled && <th>解除白名单限制</th>}
                <th>税友特权</th>
                <th>调用次数</th><th>成功查得数</th>
                <th>发票+税务(元)</th><th>单发票(元)</th><th>单税务(元)</th>
                <th>密钥创建时间</th><th>过期日期</th><th>创建时间</th><th>操作</th>
              </tr>
            </thead>
            <tbody>
              {visibleUsers.map((u) => (
                <tr key={u.licenseId}>
                  <td><code>{u.appKey}</code></td>
                  <td>{u.name || '-'}</td>
                  <td>{maskMobile(u.mobile)}</td>
                  <td><span className={'badge ' + u.status}>{u.status}</span></td>
                  <td>{dimLabel(u)}</td>
                  {allowlistEnabled && (
                    <td style={{ textAlign: 'center' }}>
                      <input
                        type="checkbox"
                        checked={!!u.allowlistExempt}
                        onChange={(e) => toggleExempt(u, e.target.checked)}
                        title="勾选即解除该客户的白名单限制；取消则照常受限制"
                      />
                    </td>
                  )}
                  <td style={{ textAlign: 'center' }}>
                    <input
                      type="checkbox"
                      checked={!!u.syPrivileged}
                      onChange={(e) => toggleSyPrivileged(u, e.target.checked)}
                      title="勾选后该客户先调税友，不受税友白名单（名单、截止时间）限制；税友查无才调下一个源"
                    />
                    {allowlistEnabled && u.syPrivileged && !u.allowlistExempt && (
                      <div className="muted" style={{ fontSize: 12 }}>
                        白名单模式下需同时解除白名单限制才生效
                      </div>
                    )}
                  </td>
                  <td><strong>{u.totalCalls}</strong></td>
                  <td><strong>{u.serviceUsed}</strong></td>
                  <td>{yuan(u.rates?.bothFen)}</td>
                  <td>{yuan(u.rates?.invoiceFen)}</td>
                  <td>{yuan(u.rates?.taxFen)}</td>
                  <td className="muted">{fmtDate(u.secretCreatedAt)}</td>
                  <td className="muted">{fmtDate(u.validTo)}</td>
                  <td className="muted">{fmtDate(u.createdAt)}</td>
                  <td className="row-actions">
                    <button
                      className="btn ghost small"
                      onClick={() =>
                        setEditing({
                          ...u,
                          // 合同价在弹窗里按「元」编辑，保存时换算回分。
                          rateBoth: u.rates?.bothFen ? u.rates.bothFen / 100 : '',
                          rateInvoice: u.rates?.invoiceFen ? u.rates.invoiceFen / 100 : '',
                          rateTax: u.rates?.taxFen ? u.rates.taxFen / 100 : '',
                        })
                      }
                    >
                      编辑
                    </button>
                    <button className="btn ghost small" onClick={() => rotate(u)}>轮换密钥</button>
                    <button className="btn danger small" onClick={() => remove(u)}>删除</button>
                  </td>
                </tr>
              ))}
              {visibleUsers.length === 0 && (
                <tr><td colSpan={allowlistEnabled ? 16 : 15} className="muted">暂无用户</td></tr>
              )}
            </tbody>
          </table>
        </div>
      </div>

      {editing && (
        <div className="modal-backdrop" onClick={() => setEditing(null)}>
          <div className="card modal" onClick={(e) => e.stopPropagation()}>
            <h2>编辑用户 — {editing.appKey}</h2>
            <div className="field">
              <label>状态</label>
              <select value={editing.status} onChange={(e) => setEditing({ ...editing, status: e.target.value })}>
                <option value="ACTIVE">ACTIVE</option>
                <option value="SUSPENDED">SUSPENDED</option>
                <option value="EXPIRED">EXPIRED</option>
              </select>
            </div>
            <div className="field">
              <label>手机号</label>
              <input value={editing.mobile || ''} onChange={(e) => setEditing({ ...editing, mobile: e.target.value })} placeholder="13800001234" />
            </div>
            <div className="field">
              <label>开通接口</label>
              <div>
                <label style={{ display: 'inline-flex', alignItems: 'center', gap: 4, marginRight: 16 }}>
                  <input
                    type="checkbox"
                    checked={!!editing.allowInvoice}
                    onChange={(e) => setEditing({ ...editing, allowInvoice: e.target.checked })}
                  />
                  发票
                </label>
                <label style={{ display: 'inline-flex', alignItems: 'center', gap: 4 }}>
                  <input
                    type="checkbox"
                    checked={!!editing.allowTax}
                    onChange={(e) => setEditing({ ...editing, allowTax: e.target.checked })}
                  />
                  税务
                </label>
              </div>
              <p className="muted">
                {editing.allowInvoice && editing.allowTax
                  ? '已自动开通票税接口（dataType=both 或不传）。'
                  : '请求超出已开通的接口时返回 1009 服务尚未开通；两项都勾选才开通票税接口。'}
              </p>
            </div>
            <p className="muted">
              合同价按【实际查得的维度】分三档计费（单位元，留空 = 走全局缺省费率）：
              两项皆得走「发票+税务」档，只查得一项走对应单项档，皆无不计费。
            </p>
            <div className="field">
              <label>合同价 · 发票+税务</label>
              <input
                type="number"
                step="0.01"
                min="0"
                value={editing.rateBoth}
                onChange={(e) => setEditing({ ...editing, rateBoth: e.target.value })}
                placeholder="缺省"
              />
            </div>
            <div className="field">
              <label>合同价 · 单发票</label>
              <input
                type="number"
                step="0.01"
                min="0"
                value={editing.rateInvoice}
                onChange={(e) => setEditing({ ...editing, rateInvoice: e.target.value })}
                placeholder="缺省"
              />
            </div>
            <div className="field">
              <label>合同价 · 单税务</label>
              <input
                type="number"
                step="0.01"
                min="0"
                value={editing.rateTax}
                onChange={(e) => setEditing({ ...editing, rateTax: e.target.value })}
                placeholder="缺省"
              />
            </div>
            <div className="field">
              <label>调用次数</label>
              <input type="number" value={editing.totalCalls} disabled readOnly />
            </div>
            <div className="field">
              <label>成功查得数</label>
              <input type="number" value={editing.serviceUsed} disabled readOnly />
            </div>
            <div className="row-actions" style={{ marginTop: 12 }}>
              <button className="btn" onClick={saveEdit}>保存</button>
              <button className="btn ghost" onClick={() => setEditing(null)}>取消</button>
            </div>
          </div>
        </div>
      )}

      {secret && (
        <div className="modal-backdrop" onClick={() => setSecret(null)}>
          <div className="card modal" onClick={(e) => e.stopPropagation()}>
            <h2>{secret.title}</h2>
            <p className="muted">uuid：<code>{secret.appKey}</code></p>
            <p className="muted">secret（仅此一次展示，请立即保存）：</p>
            <div className="secret-box">{secret.secret}</div>
            <button className="btn" onClick={() => setSecret(null)}>我已保存</button>
          </div>
        </div>
      )}
    </>
  )
}
