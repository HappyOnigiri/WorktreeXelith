-- 貸出先の絶対パス。symlink の文字列と比べて、wx が作ったものだけを消す根拠にする。
-- 貸出時に記録するのは、workspace の登録が forget で消えた後も後始末を続けられるようにするためである。
ALTER TABLE sessions ADD COLUMN lease_link_target TEXT;
