-- 定期清理过期的临时短链，并依据 JSON 冷存储核对共享字典和计数。
-- 冷存储仍有效但缺失的条目，在共享字典有空间时重新装载。
-- 各工作进程收到请求后注册定时器，清理任务通过共享锁协调执行。
--
-- su_exp 条目的 TTL 为 0，使清理任务仍可读取过期时间。
-- su_url 使用共享字典的 TTL，使过期链接及时停止跳转。

local time_util = require "shorturl.util.time"
local url_util = require "shorturl.util.url"
local cold_lock = require "shorturl.cold_lock"
local cold_data = require "shorturl.cold_data"

local M = {}

local function restore_entry(su_url, su_exp, code, url, exp, ttl)
    local ok, err = su_url:safe_set(code, url, ttl)
    if not ok then return nil, err end
    return su_exp:safe_set(code, exp, 0)
end

--- 执行过期清理，由 ngx.timer.every 调用。
-- @param premature boolean 定时器提前结束时为 true。
function M.run(premature)
    if premature then return end
    -- 切换模式并重载时，旧工作进程的定时器可能仍在运行。
    if ngx.shared.su_meta:get("runtime_mode") == "manual" then return end

    local su_url = ngx.shared.su_url
    local su_exp = ngx.shared.su_exp
    local su_meta = ngx.shared.su_meta

    -- 锁绑定持有者；原锁到期后，不释放后来者取得的锁。
    local expire_interval = tonumber(su_meta:get("expire_interval")) or 3600
    if expire_interval <= 0 then expire_interval = 3600 end
    local lock_ttl = math.max(expire_interval, 60)
    local owner = tostring(ngx.worker.pid()) .. ":" .. tostring(ngx.now())
    local ok, err = su_meta:add("lock_sweep", owner, lock_ttl)
    if not ok then return end

    local perm_path, temp_path = su_meta:get("perm_path"), su_meta:get("temp_path")
    local pok, perr = cold_lock.with(perm_path, temp_path, false, function()
        local now_epoch = ngx.time()
        local perm_data, temp_data, load_err = cold_data.load_pair(perm_path, temp_path)
        if not perm_data or not temp_data then
            error(load_err)
        end

        -- 先建立有效冷记录的索引，再释放两个字典各自留下的孤儿。
        local expected, temp_expiry = {}, {}
        local actual_perm = 0
        local actual_temp = 0
        for code, entry in pairs(perm_data) do
            if type(code) == "string" and type(entry) == "table" and url_util.check(entry.url) then
                expected[code] = entry
            end
        end
        for code, entry in pairs(temp_data) do
            if type(code) == "string" and type(entry) == "table" and url_util.check(entry.url) then
                local exp_epoch = time_util.parse_iso8601(entry.t)
                if exp_epoch and exp_epoch > now_epoch then
                    expected[code] = entry
                    temp_expiry[code] = exp_epoch
                end
            end
        end

        local function remove_orphans(dict)
            for _, code in ipairs(dict:get_keys(0)) do
                if not expected[code] and not su_meta:get("mutation:" .. code) then
                    su_url:delete(code)
                    su_exp:delete(code)
                end
            end
        end
        remove_orphans(su_url)
        remove_orphans(su_exp)

        local capacity_degraded = false
        for code, entry in pairs(expected) do
            local expires = temp_expiry[code]
            local exp = expires and entry.t or "0"
            if not su_meta:get("mutation:" .. code)
               and (su_url:get(code) ~= entry.url or su_exp:get(code) ~= exp) then
                local ttl = expires and expires - now_epoch or 0
                local restored, reason = restore_entry(su_url, su_exp, code, entry.url, exp, ttl)
                if not restored then
                    su_url:delete(code)
                    su_exp:delete(code)
                    if not capacity_degraded then
                        ngx.log(ngx.ERR, "ShortURL: cold restore failed for code=", code, " reason=", tostring(reason))
                    end
                    capacity_degraded = true
                end
            end
            -- 只统计已存在且与有效冷记录一致的热条目；恢复失败不增加计数。
            if su_url:get(code) == entry.url and su_exp:get(code) == exp then
                if expires then actual_temp = actual_temp + 1
                else actual_perm = actual_perm + 1 end
            end
        end
        su_meta:set("perm_count", actual_perm)
        su_meta:set("temp_count", actual_temp)
        su_meta:set("capacity_degraded", capacity_degraded)
    end)

    if su_meta:get("lock_sweep") == owner then
        su_meta:delete("lock_sweep")
    end
    if not pok and perr == "busy" then
        if su_meta:safe_add("sweep_retry", true, 5) then
            local scheduled = ngx.timer.at(1, function(stopping)
                su_meta:delete("sweep_retry")
                M.run(stopping)
            end)
            if not scheduled then su_meta:delete("sweep_retry") end
        end
    elseif not pok then
        ngx.log(ngx.ERR, "ShortURL: expire_sweep error: ", perr)
    end
end

return M
