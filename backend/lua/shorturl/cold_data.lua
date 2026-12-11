local cjson = require "cjson.safe"

local M = {
    max_file_bytes = 160 * 1024 * 1024,
    max_entries = 60000,
}

function M.read_file(path, limit)
    local file, err = io.open(path, "rb")
    if not file then return nil, "cannot read " .. path .. ": " .. tostring(err) end
    local size = file:seek("end")
    if not size or size == 0 or size > limit or not file:seek("set", 0) then
        file:close()
        return nil, "invalid file size: " .. path
    end
    local raw = file:read(size + 1)
    file:close()
    if not raw or #raw ~= size then return nil, "file changed while reading: " .. path end
    return raw
end

local function load(path)
    local raw, err = M.read_file(path, M.max_file_bytes)
    if not raw then return nil, err end
    local data, decode_err = cjson.decode(raw)
    if type(data) ~= "table" or type(data.d) ~= "table" then
        return nil, "invalid cold file " .. path .. ": " .. tostring(decode_err)
    end
    return data.d
end

-- 调用者在持有冷库锁期间读取同一对文件。
function M.load_pair(perm_path, temp_path)
    local perm, err = load(perm_path)
    if not perm then return nil, nil, err end
    local temp
    temp, err = load(temp_path)
    if not temp then return nil, nil, err end
    local count = 0
    for _, data in ipairs({ perm, temp }) do
        for _ in pairs(data) do
            count = count + 1
            if count > M.max_entries then return nil, nil, "cold entry limit exceeded" end
        end
    end
    return perm, temp
end

return M
