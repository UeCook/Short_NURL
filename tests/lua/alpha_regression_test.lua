package.path = "backend/lua/?.lua;tests/lua/?.lua;" .. package.path
local json = require "cjson.safe"
local helper = require "helper"
local config = require "shorturl.config"
local failed = 0
local function check(name, fn)
    local ok, err = pcall(fn)
    print((ok and "PASS " or "FAIL ") .. name .. (ok and "" or ": " .. tostring(err)))
    if not ok then failed = failed + 1 end
end
local function env_set()
    local env = helper.new()
    ngx.shared.su_meta:set("perm_count", 0)
    ngx.shared.su_meta:set("temp_count", 0)
    ngx.req.read_body = function() end
    local module = helper.module("shorturl.internal_set")
    local function set(code, url, ttl, exp)
        ngx.status = nil
        ngx.req.get_body_data = function()
            return json.encode({code=code, url=url, ttl=ttl, exp_str=exp})
        end
        return module.handle()
    end
    return env, set
end
local function expiry(env, offset)
    return os.date("!%Y-%m-%dT%H:%M:%S+00:00", env.now + offset)
end
check("expired_internal_set_sends_http_409_before_body", function()
    local env, set = env_set()
    local status
    ngx.say = function() status = ngx.status or 200 end
    set("exp1", "https://8.8.8.8/expired", 10, expiry(env, -10))
    assert(status == 409, "status at body send = " .. tostring(status))
end)
check("expired_temp_reuse_does_not_double_count", function()
    local env, set = env_set()
    set("t001", "https://8.8.8.8/old", 10, expiry(env, 10))
    env:advance(20)
    set("t001", "https://8.8.8.8/new", 60, expiry(env, 60))
    assert(ngx.shared.su_meta:get("temp_count") == 1,
        "temp_count = " .. tostring(ngx.shared.su_meta:get("temp_count")))
end)
check("temp_to_perm_overwrite_updates_both_counts", function()
    local env, set = env_set()
    set("t001", "https://8.8.8.8/temp", 60, expiry(env, 60))
    set("t001", "https://8.8.8.8/perm", 0, "0")
    assert(ngx.shared.su_meta:get("temp_count") == 0 and ngx.shared.su_meta:get("perm_count") == 1,
        "temp=" .. tostring(ngx.shared.su_meta:get("temp_count")) .. " perm=" .. tostring(ngx.shared.su_meta:get("perm_count")))
end)
check("full_hot_store_preserves_existing_links_and_reports_failure", function()
    local env, set = env_set()
    set("x001", "https://example.com/old", 0, "0")
    local urls, meta = ngx.shared.su_url, ngx.shared.su_meta
    urls.fail = function(code) return code == "x002" end
    set("x002", "https://example.com/new", 0, "0")
    assert(env.response.status == 500)
    assert(urls:get("x001") == "https://example.com/old")
    assert(urls.unsafe_writes == 0 and meta:get("perm_count") == 1)
    assert(meta:get("capacity_degraded") == true)
end)
check("rollback_does_not_restore_corrupt_expiry_as_permanent", function()
    local env, set = env_set()
    ngx.shared.su_url:set("r001", "https://8.8.8.8/old", 5)
    ngx.shared.su_exp:set("r001", "corrupt-expiry", 0)
    ngx.shared.su_exp.fail = function(code) return code == "r001" end
    set("r001", "https://8.8.8.8/new", 0, "0")
    env:advance(10)
    assert(ngx.shared.su_url:get("r001") == nil, "old URL still lives beyond its original TTL")
end)
check("rollback_does_not_resurrect_expired_temp_record", function()
    local env, set = env_set()
    ngx.shared.su_url:set("r001", "https://8.8.8.8/old", 5)
    ngx.shared.su_exp:set("r001", expiry(env, -1), 0)
    ngx.shared.su_exp.fail = function(code) return code == "r001" end
    set("r001", "https://8.8.8.8/new", 0, "0")
    assert(ngx.shared.su_url:get("r001") == nil, "expired URL was restored during rollback")
end)
check("rollback_removes_old_url_when_expiry_metadata_is_missing", function()
    local env, set = env_set()
    ngx.shared.su_url:set("r001", "https://8.8.8.8/old", 5)
    ngx.shared.su_exp.fail = function(code) return code == "r001" end
    set("r001", "https://8.8.8.8/new", 0, "0")
    assert(ngx.shared.su_url:get("r001") == nil, "unknown old expiry was converted to permanent")
    assert(env.response.status == 500)
end)
check("rollback_preserves_known_permanent_and_live_temporary_records", function()
    for _, temporary in ipairs({false, true}) do
        local env, set = env_set()
        ngx.shared.su_url:set("r001", "https://8.8.8.8/old", temporary and 5 or 0)
        ngx.shared.su_exp:set("r001", temporary and expiry(env, 5) or "0", 0)
        ngx.shared.su_exp.fail = function(code) return code == "r001" end
        set("r001", "https://8.8.8.8/new", 0, "0")
        assert(ngx.shared.su_url:get("r001") == "https://8.8.8.8/old", "valid rollback target was lost")
        env:advance(6)
        assert((ngx.shared.su_url:get("r001") ~= nil) == not temporary)
    end
end)
check("redirect_counter_expiry_race_retries", function()
    local env = helper.new()
    config.redirect_guard = {enabled=true, global_requests_per_second=10,
        miss_window_seconds=5, max_misses=3, ban_seconds=10}
    local guard = helper.module("shorturl.redirect_guard")
    local dict, expired = ngx.shared.su_blocklist, false
    local original = dict.incr
    dict.incr = function(self, key, amount)
        if not expired and key:match("^scan:g:") then
            expired = true; self:delete(key); return nil, "not found"
        end
        return original(self, key, amount)
    end
    local ok, status = guard.before()
    assert(ok, "valid request rejected with " .. tostring(status))
end)
local function sweep_env(entries, take_over)
    local env = helper.new()
    local dir = assert(os.getenv("NURL_LUA_TEST_TMP"))
    local perm, temp = dir .. "/probe-perm.json", dir .. "/probe-temp.json"
    local function write(path, data)
        local f = assert(io.open(path, "wb")); assert(f:write(assert(json.encode(data)))); assert(f:close())
    end
    write(perm, {v=1, d=entries})
    write(temp, {v=1, d={}})
    -- Sweep uses the same shared-dict enumeration API as OpenResty.
    for _, dict in ipairs({ngx.shared.su_url, ngx.shared.su_exp}) do
        function dict:get_keys()
            local result = {}
            for key in pairs(self.values) do if self:get(key) ~= nil then result[#result+1] = key end end
            return result
        end
    end
    ngx.shared.su_meta:set("perm_path", perm)
    ngx.shared.su_meta:set("temp_path", temp)
    ngx.shared.su_meta:set("expire_interval", 60)
    package.loaded["shorturl.cold_lock"] = {with=function(_, _, _, fn)
        if take_over then ngx.shared.su_meta:set("lock_sweep", "other-worker", 60) end
        return pcall(fn)
    end}
    return env, helper.module("shorturl.expire_sweep")
end
check("sweep_preserves_another_workers_lock", function()
    local env, sweep = sweep_env({}, true)
    sweep.run(false)
    assert(ngx.shared.su_meta:get("lock_sweep") == "other-worker", "new owner's lock was removed")
end)
check("sweep_does_not_count_rejected_cold_urls", function()
    local env, sweep = sweep_env({good={url="https://8.8.8.8/ok"}, bad={url="http://127.0.0.1/private"}})
    sweep.run(false)
    assert(ngx.shared.su_meta:get("perm_count") == 1,
        "perm_count = " .. tostring(ngx.shared.su_meta:get("perm_count")))
end)
check("sweep_does_not_count_failed_hot_restores", function()
    local env, sweep = sweep_env({good={url="https://8.8.8.8/ok"}})
    ngx.shared.su_exp.fail = function() return true end
    sweep.run(false)
    assert(ngx.shared.su_meta:get("perm_count") == 0, "failed restore inflated hot count")
    assert(ngx.shared.su_url:get("good") == nil, "failed restore left a partial URL entry")
end)
check("sweep_removes_url_without_expiry_or_cold_record", function()
    local env, sweep = sweep_env({})
    ngx.shared.su_url:set("stale", "https://8.8.8.8/deleted", 0)
    sweep.run(false)
    assert(ngx.shared.su_url:get("stale") == nil, "deleted link survived reconciliation")
end)
check("sweep_corrects_stale_hot_target_from_cold_record", function()
    local env, sweep = sweep_env({same={url="https://8.8.8.8/new"}})
    ngx.shared.su_url:set("same", "https://8.8.8.8/old", 0)
    ngx.shared.su_exp:set("same", "0", 0)
    sweep.run(false)
    assert(ngx.shared.su_url:get("same") == "https://8.8.8.8/new", "stale URL was retained")
end)
check("manual_failed_timer_registration_stays_unavailable", function()
    local env = helper.new()
    local manual = helper.module("shorturl.manual")
    env.timer_error = true
    local opts = {perm_path="/tmp/p.json", temp_path="/tmp/t.json", interval=1, max_file_bytes=1024, max_entries=10}
    assert(not manual.start(opts))
    ngx.shared.su_manual:set("active", 1)
    ngx.shared.su_manual:set("meta:1", json.encode({generation="1", perm_path=opts.perm_path, temp_path=opts.temp_path}))
    local _, err = manual.lookup("abc")
    assert(err == "unavailable", "failed start was treated as ready")
end)
print("FAILED_PROBES=" .. failed)
os.exit(failed == 0 and 0 or 1)
