-- 0012：客户级「解除白名单限制」开关 — 仅在全局上游白名单（upstream_allowlist_enabled）
-- 开启时生效。勾选（TRUE）= 该客户整体绕过上游白名单税号校验；未勾选（FALSE，缺省）=
-- 照常受白名单限制。非白名单模式下该字段不参与判定。
--
-- 缺省 FALSE：存量客户上线后行为不变（照常受白名单约束，需要在后台手动放行）。

ALTER TABLE license ADD COLUMN IF NOT EXISTS allowlist_exempt BOOLEAN NOT NULL DEFAULT FALSE;
