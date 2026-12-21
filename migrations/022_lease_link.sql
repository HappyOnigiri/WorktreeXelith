-- wx new --link が元の指定パスに作る symlink の絶対パス。返却時に daemon が symlink だけを消し、記録も消す。
-- NULL は symlink を持たないか、後始末が済んだことを表す。
ALTER TABLE sessions ADD COLUMN lease_link_path TEXT;
