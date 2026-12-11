package httpapi

import (
	"bufio"
	"encoding/json"
	"iter"
	"net/http"
	"strconv"

	"github.com/UeCook/Short_NURL/internal/link"
)

func (st *requestState) handleList(w http.ResponseWriter) {
	query := st.r.URL.Query()
	limit, offset := 0, 0
	if query.Has("limit") || query.Has("offset") {
		var err error
		limit, err = strconv.Atoi(query.Get("limit"))
		if err != nil || limit < 1 || limit > 1000 {
			writeError(w, st.channel, http.StatusBadRequest, "invalid_pagination", "limit 必须介于 1 和 1000 之间")
			return
		}
		if query.Has("offset") {
			offset, err = strconv.Atoi(query.Get("offset"))
			if err != nil || offset < 0 {
				writeError(w, st.channel, http.StatusBadRequest, "invalid_pagination", "offset 必须为非负整数")
				return
			}
		}
	}
	result := st.server.Links.ListRows(st.authCtx)
	if !result.OK {
		st.respondBiz(w, st.channel, result)
		return
	}
	rows := result.Data.(link.ListRows)
	w.Header().Set("Content-Type", contentTypeJSON)
	if err := writeList(w, rows, limit, offset); err != nil {
		st.server.Log.Debug("[list] 响应流中断", "err", err)
	}
}

func writeList(w http.ResponseWriter, rows link.ListRows, limit, offset int) error {
	out := bufio.NewWriterSize(w, 32*1024)
	enc := json.NewEncoder(out)
	enc.SetEscapeHTML(false)
	if _, err := out.WriteString(`{"permanent":[`); err != nil {
		return err
	}
	morePerm, err := writeListRows(out, enc, rows.Permanent, limit, offset)
	if err != nil {
		return err
	}
	if _, err := out.WriteString(`],"temporary":[`); err != nil {
		return err
	}
	moreTemp, err := writeListRows(out, enc, rows.Temporary, limit, offset)
	if err != nil {
		return err
	}
	if _, err := out.WriteString("]"); err != nil {
		return err
	}
	if morePerm || moreTemp {
		if _, err := out.WriteString(`,"next_offset":` + strconv.Itoa(offset+limit)); err != nil {
			return err
		}
	}
	if err := out.WriteByte('}'); err != nil {
		return err
	}
	return out.Flush()
}

func writeListRows(out *bufio.Writer, enc *json.Encoder, rows iter.Seq[link.ListItem], limit, offset int) (bool, error) {
	written := 0
	for row := range rows {
		if offset > 0 {
			offset--
			continue
		}
		if limit != 0 && written == limit {
			return true, nil
		}
		if written > 0 {
			if err := out.WriteByte(','); err != nil {
				return false, err
			}
		}
		if err := enc.Encode(row); err != nil {
			return false, err
		}
		written++
	}
	return false, nil
}
