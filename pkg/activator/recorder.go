/*
 * Copyright 2025 The https://github.com/agent-sandbox/agent-sandbox Authors.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package activator

import (
	"context"

	"github.com/agent-sandbox/agent-sandbox/pkg/client"
	"github.com/agent-sandbox/agent-sandbox/pkg/config"
	v1 "k8s.io/api/apps/v1"
	v1meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
)

func GetRecorder(ctx context.Context) record.EventRecorder {
	r := client.CreateRecorderEventImpl(ctx, ComponentName)
	return r
}

func RecordEvent(r record.EventRecorder, eventType string, name string, reason string, message string) {
	RecordAnnotatedEvent(r, nil, eventType, name, reason, message)
}

// RecordAnnotatedEvent records an event on the sandbox ReplicaSet name, with annotations stored on
// the Event object (structured data readers can filter on, e.g. lifecycle events).
func RecordAnnotatedEvent(r record.EventRecorder, annotations map[string]string, eventType string, name string, reason string, message string) {
	obj := &v1.ReplicaSet{
		TypeMeta: v1meta.TypeMeta{
			Kind:       "ReplicaSet",
			APIVersion: "apps/v1",
		},
		ObjectMeta: v1meta.ObjectMeta{
			Name:      name,
			Namespace: config.Cfg.SandboxNamespace,
		},
	}

	if len(annotations) == 0 {
		r.Event(obj, eventType, reason, message)
		return
	}
	r.AnnotatedEventf(obj, annotations, eventType, reason, "%s", message)
}
