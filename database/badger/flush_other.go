// Copyright © 2022 Meroxa, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

//go:build !darwin

package badger

// newFlusher is a no-op off macOS: on Linux badger's msync(MS_SYNC) reaches
// stable storage, so nothing extra is needed after a commit.
func newFlusher(string) (flush, closeFn func() error, err error) {
	return nil, nil, nil
}

// probeFlusher has nothing to probe off macOS.
func probeFlusher(func() error, string) error { return nil }
