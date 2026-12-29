// Package adderutils provides some utilities for adding content to cluster.
package adderutils

import (
	"context"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"sync"

	"github.com/ipfs-cluster/ipfs-cluster/adder"
	"github.com/ipfs-cluster/ipfs-cluster/adder/sharding"
	"github.com/ipfs-cluster/ipfs-cluster/adder/single"
	"github.com/ipfs-cluster/ipfs-cluster/api"

	logging "github.com/ipfs/go-log/v2"
	rpc "github.com/libp2p/go-libp2p-gorpc"
)

var logger = logging.Logger("adder")

// AddMultipartHTTPHandler is a helper function to add content
// uploaded using a multipart request. The outputTransform parameter
// allows to customize the http response output format to something
// else than api.AddedOutput objects. For the default format, failures before
// the first result return a JSON error. Streaming errors are also reported
// in the X-Stream-Error trailer.
func AddMultipartHTTPHandler(
	ctx context.Context,
	rpc *rpc.Client,
	params api.AddParams,
	reader *multipart.Reader,
	w http.ResponseWriter,
	outputTransform func(api.AddedOutput) interface{},
) (api.Cid, error) {
	var dags adder.ClusterDAGService
	output := make(chan api.AddedOutput, 200)

	if params.Shard {
		dags = sharding.New(ctx, rpc, params, output)
	} else {
		dags = single.New(ctx, rpc, params, params.Local)
	}
	defer dags.Close()

	customOutput := outputTransform != nil
	if !customOutput {
		outputTransform = func(in api.AddedOutput) interface{} { return in }
	}

	// This must be application/json otherwise go-ipfs client
	// will break.
	w.Header().Set("Content-Type", "application/json")
	// Browsers should not cache these responses.
	w.Header().Set("Cache-Control", "no-cache")
	// We need to ask the clients to close the connection
	// (no keep-alive) of things break badly when adding.
	// https://github.com/ipfs/go-ipfs-cmds/pull/116
	w.Header().Set("Connection", "close")

	var wg sync.WaitGroup
	if !params.StreamChannels {
		// in this case we buffer responses in memory and
		// return them as a valid JSON array.
		wg.Add(1)
		var bufOutput []interface{} // a slice of transformed AddedOutput
		go func() {
			defer wg.Done()
			bufOutput = buildOutput(output, outputTransform)
		}()

		add := adder.New(dags, params, output)
		root, err := add.FromMultipart(ctx, reader)
		wg.Wait()
		if err != nil {
			logger.Error(err)
			writeAddError(w, err)
			return root, err
		}
		w.WriteHeader(http.StatusOK)
		json.NewEncoder(w).Encode(bufOutput)
		return root, nil
	}

	// handle stream-adding. This should be the default.

	// https://github.com/ipfs-shipyard/ipfs-companion/issues/600
	w.Header().Set("X-Chunked-Output", "1")
	// Used by go-ipfs to signal errors half-way through the stream.
	w.Header().Set("Trailer", "X-Stream-Error")
	// Keep the IPFS proxy's custom stream format. For REST, let the first
	// result commit the status so an earlier failure can still return 500.
	if customOutput {
		w.WriteHeader(http.StatusOK)
	}
	var started bool
	wg.Add(1)
	go func() {
		defer wg.Done()
		started = streamOutput(w, output, outputTransform)
	}()
	add := adder.New(dags, params, output)
	root, err := add.FromMultipart(ctx, reader)
	// Drain queued progress before deciding whether the stream has started.
	wg.Wait()
	if err != nil {
		logger.Error(err)
		if !started && !customOutput {
			w.Header().Del("X-Chunked-Output")
			writeAddError(w, err)
		}
		w.Header().Set("X-Stream-Error", err.Error())
	}
	return root, err
}

func writeAddError(w http.ResponseWriter, err error) {
	w.WriteHeader(http.StatusInternalServerError)
	errorResp := api.Error{
		Code:    http.StatusInternalServerError,
		Message: err.Error(),
	}
	if err := json.NewEncoder(w).Encode(errorResp); err != nil {
		logger.Error(err)
	}
}

func streamOutput(w http.ResponseWriter, output chan api.AddedOutput, transform func(api.AddedOutput) interface{}) bool {
	flusher, flush := w.(http.Flusher)
	enc := json.NewEncoder(w)
	started := false
	for v := range output {
		started = true
		err := enc.Encode(transform(v))
		if err != nil {
			logger.Error(err)
			break
		}
		if flush {
			flusher.Flush()
		}
	}
	return started
}

func buildOutput(output chan api.AddedOutput, transform func(api.AddedOutput) interface{}) []interface{} {
	var finalOutput []interface{}
	for v := range output {
		finalOutput = append(finalOutput, transform(v))
	}
	return finalOutput
}
