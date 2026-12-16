/*
Copyright The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package apihelpers

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/google/go-cmp/cmp"

	metainternalversionscheme "k8s.io/apimachinery/pkg/apis/meta/internalversion/scheme"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	metav1beta1 "k8s.io/apimachinery/pkg/apis/meta/v1beta1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/runtime/serializer/protobuf"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apiserver/pkg/features"
	utilfeature "k8s.io/apiserver/pkg/util/feature"
	featuregatetesting "k8s.io/component-base/featuregate/testing"
	"k8s.io/utils/ptr"
)

type writeCountingBuffer struct {
	writeCount int
	bytes.Buffer
}

func (b *writeCountingBuffer) Write(p []byte) (int, error) {
	b.writeCount++
	return b.Buffer.Write(p)
}

type recordingAllocator struct {
	calls    int
	maxAlloc uint64
}

func (a *recordingAllocator) Allocate(n uint64) []byte {
	a.calls++
	if n > a.maxAlloc {
		a.maxAlloc = n
	}
	return make([]byte, n)
}

func TestGetMetaInternalVersionCodecsStreaming(t *testing.T) {
	makeItems := func(gv schema.GroupVersion, n int) []metav1.PartialObjectMetadata {
		gvk := gv.WithKind("PartialObjectMetadata")
		items := make([]metav1.PartialObjectMetadata, n)
		for i := range n {
			items[i] = metav1.PartialObjectMetadata{
				TypeMeta: metav1.TypeMeta{
					APIVersion: gvk.GroupVersion().String(),
					Kind:       gvk.Kind,
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:            fmt.Sprintf("item-%d", i),
					Namespace:       "default",
					UID:             types.UID(fmt.Sprintf("uid-%d", i)),
					ResourceVersion: fmt.Sprintf("%d", 100+i),
					Labels:          map[string]string{"app": "test"},
				},
			}
		}
		return items
	}

	v1List := &metav1.PartialObjectMetadataList{
		ListMeta: metav1.ListMeta{
			ResourceVersion:    "200",
			Continue:           "token",
			RemainingItemCount: ptr.To[int64](7),
		},
		Items: makeItems(metav1.SchemeGroupVersion, 5),
	}

	// v1beta1.PartialObjectMetadataList has swapped protobuf tags (items=1, metadata=2),
	// so protobuf encoding falls back to non-streaming while JSON still streams.
	v1beta1List := &metav1beta1.PartialObjectMetadataList{
		ListMeta: metav1.ListMeta{
			ResourceVersion: "300",
			Continue:        "v1beta1-token",
		},
		Items: makeItems(metav1beta1.SchemeGroupVersion, 5),
	}

	table := &metav1.Table{
		ListMeta:          metav1.ListMeta{ResourceVersion: "400"},
		ColumnDefinitions: []metav1.TableColumnDefinition{{Name: "Name", Type: "string"}},
		Rows: []metav1.TableRow{
			{Cells: []any{"item-0"}},
			{Cells: []any{"item-1"}},
		},
	}

	for _, cborEnabled := range []bool{false, true} {
		t.Run(fmt.Sprintf("CBOR=%v", cborEnabled), func(t *testing.T) {
			featuregatetesting.SetFeatureGateDuringTest(t, utilfeature.DefaultFeatureGate, features.CBORServingAndStorage, cborEnabled)
			codecs := GetMetaInternalVersionCodecs()

			t.Run("protobuf", func(t *testing.T) {
				info, ok := runtime.SerializerInfoForMediaType(codecs.SupportedMediaTypes(), runtime.ContentTypeProtobuf)
				if !ok {
					t.Fatal("protobuf serializer not found")
				}
				refInfo, ok := runtime.SerializerInfoForMediaType(metainternalversionscheme.Codecs.SupportedMediaTypes(), runtime.ContentTypeProtobuf)
				if !ok {
					t.Fatal("reference protobuf serializer not found")
				}

				for _, tc := range []struct {
					name            string
					gv              schema.GroupVersion
					obj             runtime.Object
					expectStreaming bool
					expectAllocCall int
				}{
					{
						name:            "v1 PartialObjectMetadataList",
						gv:              metav1.SchemeGroupVersion,
						obj:             v1List,
						expectStreaming: true,
						expectAllocCall: 1 + len(v1List.Items),
					},
					{
						name:            "v1beta1 PartialObjectMetadataList fallback",
						gv:              metav1beta1.SchemeGroupVersion,
						obj:             v1beta1List,
						expectStreaming: false,
						expectAllocCall: 1,
					},
				} {
					t.Run(tc.name, func(t *testing.T) {
						enc := codecs.EncoderForVersion(info.Serializer, tc.gv).(runtime.EncoderWithAllocator)
						var buf writeCountingBuffer
						alloc := &recordingAllocator{}
						if err := enc.EncodeWithAllocator(tc.obj, &buf, alloc); err != nil {
							t.Fatalf("EncodeWithAllocator failed: %v", err)
						}

						if alloc.calls != tc.expectAllocCall {
							t.Errorf("Allocate calls = %d, want %d", alloc.calls, tc.expectAllocCall)
						}
						if tc.expectStreaming {
							if buf.writeCount <= 1 {
								t.Errorf("expected streaming writes, got writeCount=%d", buf.writeCount)
							}
							if alloc.maxAlloc >= uint64(buf.Len()) {
								t.Errorf("peak Allocate(%d) should be smaller than wire size %d", alloc.maxAlloc, buf.Len())
							}
						} else if buf.writeCount != 1 {
							t.Errorf("expected non-streaming fallback (writeCount=1), got %d", buf.writeCount)
						}

						var refBuf bytes.Buffer
						if err := metainternalversionscheme.Codecs.EncoderForVersion(refInfo.Serializer, tc.gv).Encode(tc.obj, &refBuf); err != nil {
							t.Fatalf("reference Encode failed: %v", err)
						}
						if !bytes.Equal(buf.Bytes(), refBuf.Bytes()) {
							t.Errorf("wire output differs from non-streaming encoding")
						}

						got, _, err := codecs.DecoderToVersion(info.Serializer, tc.gv).Decode(buf.Bytes(), nil, nil)
						if err != nil {
							t.Fatalf("Decode failed: %v", err)
						}
						want, _, err := metainternalversionscheme.Codecs.DecoderToVersion(refInfo.Serializer, tc.gv).Decode(refBuf.Bytes(), nil, nil)
						if err != nil {
							t.Fatalf("reference Decode failed: %v", err)
						}
						if diff := cmp.Diff(want, got); diff != "" {
							t.Errorf("decoded object mismatch (-want +got):\n%s", diff)
						}
					})
				}

				t.Run("v1 Table not protobuf marshalable", func(t *testing.T) {
					var buf bytes.Buffer
					err := codecs.EncoderForVersion(info.Serializer, metav1.SchemeGroupVersion).Encode(table, &buf)
					if !protobuf.IsNotMarshalable(err) {
						t.Fatalf("expected errNotMarshalable for Table protobuf encoding, got: %v", err)
					}
				})
			})

			t.Run("json", func(t *testing.T) {
				info, ok := runtime.SerializerInfoForMediaType(codecs.SupportedMediaTypes(), runtime.ContentTypeJSON)
				if !ok {
					t.Fatal("json serializer not found")
				}
				refInfo, ok := runtime.SerializerInfoForMediaType(metainternalversionscheme.Codecs.SupportedMediaTypes(), runtime.ContentTypeJSON)
				if !ok {
					t.Fatal("reference json serializer not found")
				}

				for _, tc := range []struct {
					name            string
					gv              schema.GroupVersion
					obj             runtime.Object
					expectStreaming bool
				}{
					{name: "v1 PartialObjectMetadataList", gv: metav1.SchemeGroupVersion, obj: v1List, expectStreaming: true},
					{name: "v1beta1 PartialObjectMetadataList", gv: metav1beta1.SchemeGroupVersion, obj: v1beta1List, expectStreaming: true},
					{name: "v1 Table fallback", gv: metav1.SchemeGroupVersion, obj: table, expectStreaming: false},
				} {
					t.Run(tc.name, func(t *testing.T) {
						var buf writeCountingBuffer
						if err := codecs.EncoderForVersion(info.Serializer, tc.gv).Encode(tc.obj, &buf); err != nil {
							t.Fatalf("Encode failed: %v", err)
						}
						if tc.expectStreaming && buf.writeCount <= 1 {
							t.Errorf("expected streaming writes, got writeCount=%d", buf.writeCount)
						}
						if !tc.expectStreaming && buf.writeCount != 1 {
							t.Errorf("expected non-streaming fallback (writeCount=1), got %d", buf.writeCount)
						}

						var refBuf bytes.Buffer
						if err := metainternalversionscheme.Codecs.EncoderForVersion(refInfo.Serializer, tc.gv).Encode(tc.obj, &refBuf); err != nil {
							t.Fatalf("reference Encode failed: %v", err)
						}
						if diff := cmp.Diff(refBuf.String(), buf.String()); diff != "" {
							t.Errorf("JSON output differs from non-streaming encoding (-want +got):\n%s", diff)
						}

						got, _, err := codecs.DecoderToVersion(info.Serializer, tc.gv).Decode(buf.Bytes(), nil, nil)
						if err != nil {
							t.Fatalf("Decode failed: %v", err)
						}
						want := tc.obj.DeepCopyObject()
						want.GetObjectKind().SetGroupVersionKind(got.GetObjectKind().GroupVersionKind())
						if diff := cmp.Diff(want, got); diff != "" {
							t.Errorf("decoded object mismatch (-want +got):\n%s", diff)
						}
					})
				}
			})
		})
	}
}
