/*
Copyright 2024 The Kubernetes Authors.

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

package quota

// projectIDReader is the kernel read behind DirectoryProjectID; a variable so
// that tests can stand in for the kernel.
var projectIDReader = readDirectoryProjectID

// DirectoryProjectID returns the XFS or ext4 project ID the directory at path
// carries, 0 for none. A symbolic link or a file is an error.
func DirectoryProjectID(path string) (uint32, error) { return projectIDReader(path) }
