-- 0013：客户级「税友特权」开关 — 勾选（TRUE）= 该客户的请求先调税友 sy，不做任何 sy
-- 限制判断（sy CSV 名单、allowUntil 截止时间都不看），税友没查到数据才按现有规则调下一个源。
-- 与全局上游白名单相互独立；唯一例外：白名单模式开启而该客户未「解除白名单限制」时，
-- 特权不生效，完全按白名单规则走。
--
-- 缺省 FALSE：存量客户上线后行为不变。

ALTER TABLE license ADD COLUMN IF NOT EXISTS sy_privileged BOOLEAN NOT NULL DEFAULT FALSE;
