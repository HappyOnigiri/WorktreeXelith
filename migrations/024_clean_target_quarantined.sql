-- clear の受付時点で slot が隔離済みだったか。受付後の保存失敗で隔離された slot を、作業ごと削除しないために区別する。
-- 既存の実行中 run は 0 のままになり、隔離 slot を削除せず残す側へ倒れる。
ALTER TABLE clean_targets ADD COLUMN accepted_quarantined INTEGER NOT NULL DEFAULT 0;
