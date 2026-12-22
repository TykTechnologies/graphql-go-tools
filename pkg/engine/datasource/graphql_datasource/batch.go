package graphql_datasource

import (
	"bytes"
	"fmt"

	"github.com/buger/jsonparser"

	"github.com/TykTechnologies/graphql-go-tools/pkg/engine/resolve"
	"github.com/TykTechnologies/graphql-go-tools/pkg/fastbuffer"
	"github.com/TykTechnologies/graphql-go-tools/pkg/lexer/literal"
	"github.com/TykTechnologies/graphql-go-tools/pkg/pool"
)

var representationPath = []string{"body", "variables", "representations"}

type Batch struct {
	resultedInput    *fastbuffer.FastBuffer
	responseMappings []inputResponseBufferMappings
	batchSize        int
}

// inputResponseBufferMappings defines the relationship between input containing an _entities Query
// and the output buffers, the response needs to be mapped to
type inputResponseBufferMappings struct {
	// responseIndex is the array position of the response
	responseIndex int
	// originalInput is the original input of a response to allow comparing and deduplication
	originalInput []byte
	// assignedBufferIndices are the buffers to which the response needs to be assigned
	assignedBufferIndices []int

	skip bool
}

func NewBatchFactory() *BatchFactory {
	return &BatchFactory{}
}

type BatchFactory struct{}

func (b *BatchFactory) CreateBatch(inputs [][]byte) (resolve.DataSourceBatch, error) {
	if len(inputs) == 0 {
		return nil, nil
	}

	resultedInput := pool.FastBuffer.Get()

	responseMappings, batchSize, err := b.multiplexBatch(resultedInput, inputs)
	if err != nil || resultedInput.Len() == 0 {
		pool.FastBuffer.Put(resultedInput)
		return nil, err
	}

	return &Batch{
		resultedInput:    resultedInput,
		responseMappings: responseMappings,
		batchSize:        batchSize,
	}, nil
}

func (b *Batch) Input() *fastbuffer.FastBuffer {
	return b.resultedInput
}

func (b *Batch) Demultiplex(responseBufPair *resolve.BufPair, bufPairs []*resolve.BufPair) (err error) {
	defer pool.FastBuffer.Put(b.resultedInput)

	if b.batchSize != len(bufPairs) {
		return fmt.Errorf("expected %d buf pairs", b.batchSize)
	}

	if err = b.demultiplexBatch(responseBufPair, b.responseMappings, bufPairs); err != nil {
		return err
	}

	return
}

func (b *BatchFactory) multiplexBatch(out *fastbuffer.FastBuffer, inputs [][]byte) (responseMappings []inputResponseBufferMappings, batchSize int, err error) {
	var responseIdxMap = make(map[string]int, len(inputs))

	if len(inputs) == 0 {
		return nil, 0, nil
	}

	variablesBuf := pool.FastBuffer.Get()
	defer pool.FastBuffer.Put(variablesBuf)

	variablesBuf.WriteBytes(literal.LBRACK)

	var (
		variablesIdx              int
		firstInput                []byte
		firstRepresentationsStart int
		firstRepresentationsEnd   int
	)

	for i := range inputs {
		if bytes.Equal(inputs[i], literal.NULL) {
			responseMappings = append(responseMappings, inputResponseBufferMappings{
				responseIndex:         i,
				originalInput:         inputs[i],
				assignedBufferIndices: []int{i},
				skip:                  true,
			})

			if _, exists := responseIdxMap[string(inputs[i])]; !exists {
				responseIdxMap[string(inputs[i])] = variablesIdx
			}

			variablesIdx++
			continue
		}
		inputVariables, _, representationsOffset, err := jsonparser.Get(inputs[i], representationPath...)
		if err != nil {
			return nil, 0, err
		}

		if firstInput == nil {
			firstInput = inputs[i]
			firstRepresentationsStart = representationsOffset - len(inputVariables)
			firstRepresentationsEnd = representationsOffset
		}

		_, err = jsonparser.ArrayEach(inputVariables, func(value []byte, dataType jsonparser.ValueType, offset int, err error) {
			responseIndex, exists := responseIdxMap[string(value)]
			if exists {
				responseMappings[responseIndex].assignedBufferIndices = append(responseMappings[responseIndex].assignedBufferIndices, i)
				return
			}

			if variablesBuf.Len() != 1 {
				variablesBuf.WriteBytes(literal.COMMA)
			}
			variablesBuf.WriteBytes(value)

			responseMappings = append(responseMappings, inputResponseBufferMappings{
				responseIndex:         variablesIdx,
				originalInput:         value,
				assignedBufferIndices: []int{i},
			})

			if _, exists := responseIdxMap[string(value)]; !exists {
				responseIdxMap[string(value)] = variablesIdx
			}

			variablesIdx++
		})
		if err != nil {
			return nil, 0, err
		}
	}

	if firstInput == nil {
		return nil, 0, nil
	}

	variablesBuf.WriteBytes(literal.RBRACK)

	representationJson := variablesBuf.Bytes()
	representationJsonCopy := make([]byte, len(representationJson))
	copy(representationJsonCopy, representationJson)

	header := firstInput[:firstRepresentationsStart]
	trailer := firstInput[firstRepresentationsEnd:]

	out.WriteBytes(header)
	out.WriteBytes(representationJsonCopy)
	out.WriteBytes(trailer)

	return responseMappings, len(inputs), nil
}

func (b *Batch) demultiplexBatch(responsePair *resolve.BufPair, responseMappings []inputResponseBufferMappings, resultBufPairs []*resolve.BufPair) (err error) {
	firstResultIndex := -1
	for _, mapping := range responseMappings {
		if mapping.skip {
			resultBufPairs[mapping.assignedBufferIndices[0]].Data.WriteBytes(literal.NULL)
		} else if firstResultIndex == -1 {
			firstResultIndex = mapping.assignedBufferIndices[0]
		}
	}

	var outPosition int

	if responsePair.HasData() {
		_, err = jsonparser.ArrayEach(responsePair.Data.Bytes(), func(value []byte, dataType jsonparser.ValueType, offset int, err error) {
			for outPosition < len(responseMappings) && responseMappings[outPosition].skip {
				outPosition++
			}
			if outPosition >= len(responseMappings) {
				return
			}

			mapping := responseMappings[outPosition]

			for _, index := range mapping.assignedBufferIndices {
				if resultBufPairs[index].Data.Len() != 0 {
					resultBufPairs[index].Data.WriteBytes(literal.COMMA)
				}
				resultBufPairs[index].Data.WriteBytes(value)
			}

			outPosition++
		})
		if err != nil {
			return err
		}
	}

	if responsePair.HasErrors() && firstResultIndex >= 0 {
		resultBufPairs[firstResultIndex].Errors.WriteBytes(responsePair.Errors.Bytes())
	}

	return
}
