package workerproto

import "encoding/json"

// RPCError is the JSON error object returned by a failed request.
type RPCError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *RPCError) Error() string {
	if e == nil {
		return ""
	}
	return e.Message
}

type requestPayload struct {
	Method string          `json:"method"`
	Params json.RawMessage `json:"params,omitempty"`
}

type responsePayload struct {
	Result json.RawMessage `json:"result,omitempty"`
	Error  *RPCError       `json:"error,omitempty"`
}

func encodeRequest(method string, params json.RawMessage) ([]byte, error) {
	if params == nil {
		params = json.RawMessage(`{}`)
	}
	return json.Marshal(requestPayload{Method: method, Params: params})
}

func decodeRequest(payload []byte) (string, json.RawMessage, error) {
	var req requestPayload
	if err := json.Unmarshal(payload, &req); err != nil {
		return "", nil, err
	}
	if req.Method == "" {
		return "", nil, &RPCError{Code: -32600, Message: "missing method"}
	}
	return req.Method, req.Params, nil
}

func encodeResponse(result json.RawMessage, rpcErr *RPCError) ([]byte, error) {
	return json.Marshal(responsePayload{Result: result, Error: rpcErr})
}

func decodeResponse(payload []byte) (json.RawMessage, *RPCError, error) {
	var res responsePayload
	if err := json.Unmarshal(payload, &res); err != nil {
		return nil, nil, err
	}
	return res.Result, res.Error, nil
}
