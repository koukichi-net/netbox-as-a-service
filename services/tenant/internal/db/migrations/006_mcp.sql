-- テナントごとの NetBox MCP サーバー（design.md 5 章）。
-- 既存の行は無効のまま（勝手に構成を変えない。利用者がインスタンスの画面で有効にする）。新しい申請は tenant が値を入れる。
-- previous_mcp_enabled は、変更したときの変更前の値（reconfigure の巻き戻しに使う。変更中でなければ NULL）
ALTER TABLE instances
  ADD COLUMN mcp_enabled          TINYINT(1) NOT NULL DEFAULT 0 AFTER previous_plugins,
  ADD COLUMN previous_mcp_enabled TINYINT(1) NULL AFTER mcp_enabled;
