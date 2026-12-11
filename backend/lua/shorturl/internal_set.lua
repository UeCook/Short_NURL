-- Go 服务通过 POST /internal/set 写入 su_url 和 su_exp 共享字典。
-- 此接口负责热存储写入，并在新增条目时更新 su_meta 内对应的计数。

local cjson = require "cjson.safe"
local time_util = require "shorturl.util.time"
local url_util = require "shorturl.util.url"

local M = {}

local function restore_url(dict, code, old_url, old_exp)
    local ttl = 0
    if old_url and old_exp and old_exp ~= "0" then
        local epoch = time_util.parse_iso8601(old_exp)
        ttl = epoch and epoch - ngx.time() or -1
        if ttl <= 0 then old_url = nil end
    end
    if not old_url or not old_exp or not dict:safe_set(code, old_url, ttl) then
        dict:delete(code)
    end
end

function M.handle()
    ngx.req.read_body()
    local body = ngx.req.get_body_data()
    if not body then
        -- 请求体超过 client_body_buffer_size 时内容落入临时文件，
        -- get_body_data() 返回 nil，需回退 get_body_file() 读取，否则误报 "empty body"
        local fname = ngx.req.get_body_file()
        if fname then
            local f = io.open(fname, "rb")
            if f then
                body = f:read("*a")
                f:close()
            end
        end
    end

    if not body then
        ngx.status = 400
        ngx.header["Content-Type"] = "application/json"
        ngx.say('{"error":"empty body"}')
        ngx.exit(400)
        return
    end

    local params = cjson.decode(body)
    if type(params) ~= "table" or not params.code or not params.url then
        ngx.status = 400
        ngx.header["Content-Type"] = "application/json"
        ngx.say('{"error":"missing code or url"}')
        ngx.exit(400)
        return
    end

    local code = params.code
    local url = params.url
    local ttl = tonumber(params.ttl) or 0
    local exp_str = params.exp_str or "0"

    -- Lua 侧独立验证内部 API 的输入。
    local MAX_TTL = 365 * 24 * 3600  -- 对应 Go 配置中 ttl_max 的默认上限。

    -- 短码须符合 ^[0-9a-z-]{1,5}$。Lua 模式通过可选字符展开长度范围。
    if type(code) ~= "string"
       or not code:match("^[0-9a-z%-][0-9a-z%-]?[0-9a-z%-]?[0-9a-z%-]?[0-9a-z%-]?$") then
        ngx.status = 400
        ngx.header["Content-Type"] = "application/json"
        ngx.say('{"error":"invalid code"}')
        ngx.exit(400)
        return
    end

    -- url：与 Go 创建路径共用校验（方案/长度/字符/字面量私网地址）。
    local url_ok = url_util.check(url)
    if type(url) ~= "string" or not url_ok then
        ngx.status = 400
        ngx.header["Content-Type"] = "application/json"
        ngx.say('{"error":"invalid url"}')
        ngx.exit(400)
        return
    end

    -- ttl：非负整数，不超过上限
    if type(ttl) ~= "number" or ttl < 0 or ttl > MAX_TTL
       or math.floor(ttl) ~= ttl then
        ngx.status = 400
        ngx.header["Content-Type"] = "application/json"
        ngx.say('{"error":"invalid ttl"}')
        ngx.exit(400)
        return
    end

    -- exp_str：仅允许 "0"（永久）或标准 ISO 8601（临时，语义校验由 time_util 把关）
    if type(exp_str) ~= "string" or
       (exp_str ~= "0" and not exp_str:match(
           "^%d%d%d%d%-%d%d%-%d%dT%d%d:%d%d:%d%d[%+%-]%d%d:%d%d$")) then
        ngx.status = 400
        ngx.header["Content-Type"] = "application/json"
        ngx.say('{"error":"invalid exp_str"}')
        ngx.exit(400)
        return
    end

    -- exp_str 语义校验：必须可被 time_util 解析（拒绝 2026-99-45 等）
    local exp_epoch = exp_str ~= "0" and time_util.parse_iso8601(exp_str)
    if exp_str ~= "0" and not exp_epoch then
        ngx.status = 400
        ngx.header["Content-Type"] = "application/json"
        ngx.say('{"error":"invalid exp_str"}')
        ngx.exit(400)
        return
    end

    -- ttl/exp_str 一致性：永久链接 ttl==0 ⟺ exp_str=="0"
    if (ttl == 0) ~= (exp_str == "0") then
        ngx.status = 400
        ngx.header["Content-Type"] = "application/json"
        ngx.say('{"error":"ttl/exp_str mismatch"}')
        ngx.exit(400)
        return
    end
    if exp_epoch then
        ttl = math.min(ttl, exp_epoch - ngx.time())
        if ttl <= 0 then
            ngx.status = 409
            ngx.header["Content-Type"] = "application/json"
            ngx.say('{"error":"temporary link expired"}')
            return ngx.exit(409)
        end
    end
    -- ── 验证结束 ──────────────────────────────────────────────

    local su_url = ngx.shared.su_url
    local su_exp = ngx.shared.su_exp
    local su_meta = ngx.shared.su_meta

    -- Go 在同步热存储和提交冷存储期间持有该短码的操作锁。
    -- 单次读取旧值，避免 su_url 在判重与备份之间过期导致状态不一致；
    -- 同时结合 su_exp 判断旧计数归属（临时条目过期后 su_exp 仍保留至 sweep，避免重复递增或跨类型漂移）。
    local old_url = su_url:get(code)
    local old_exp = su_exp:get(code)
    local had_entry = (old_url ~= nil or old_exp ~= nil)
    local old_count_key = nil
    if old_exp ~= nil then
        old_count_key = (old_exp == "0") and "perm_count" or "temp_count"
    end

    local ok, err = su_url:safe_set(code, url, ttl)
    if not ok then
        if old_url and su_url:get(code) == nil then
            restore_url(su_url, code, old_url, old_exp)
        end
        su_meta:set("capacity_degraded", true)
        ngx.log(ngx.ERR, "ShortURL: su_url:safe_set failed for code=", code, " err=", tostring(err))
        ngx.status = 500
        ngx.header["Content-Type"] = "application/json"
        ngx.say('{"error":"shared dict write failed"}')
        ngx.exit(500)
        return
    end

    local ok2, err2 = su_exp:safe_set(code, exp_str, 0)
    if not ok2 then
        restore_url(su_url, code, old_url, old_exp)
        if old_exp and su_exp:get(code) == nil and not su_exp:safe_set(code, old_exp, 0) then
            su_url:delete(code)
        end
        su_meta:set("capacity_degraded", true)
        ngx.log(ngx.ERR, "ShortURL: su_exp:safe_set failed for code=", code, " err=", tostring(err2))
        ngx.status = 500
        ngx.header["Content-Type"] = "application/json"
        ngx.say('{"error":"su_exp write failed"}')
        return ngx.exit(500)
    end

    -- 按真实状态变更维护计数：新增 +1；跨类型覆盖时旧类型 -1（地板 0）且新类型 +1；同类型覆盖/过期复用不重复递增。
    local new_count_key = (ttl == 0) and "perm_count" or "temp_count"
    if not had_entry then
        local new_val, incr_err = su_meta:incr(new_count_key, 1, 0)
        if not new_val then
            ngx.log(ngx.WARN, "ShortURL: create incr failed for ", new_count_key, ": ", tostring(incr_err))
        end
    elseif old_count_key and old_count_key ~= new_count_key then
        local dec_val, dec_err = su_meta:incr(old_count_key, -1, 0)
        if not dec_val then
            ngx.log(ngx.WARN, "ShortURL: overwrite decr failed for ", old_count_key, ": ", tostring(dec_err))
        elseif dec_val < 0 then
            su_meta:set(old_count_key, 0)
        end
        local new_val, incr_err = su_meta:incr(new_count_key, 1, 0)
        if not new_val then
            ngx.log(ngx.WARN, "ShortURL: overwrite incr failed for ", new_count_key, ": ", tostring(incr_err))
        end
    end

    ngx.header["Content-Type"] = "application/json"
    ngx.say('{"ok":true}')
    ngx.exit(200)
end

return M
