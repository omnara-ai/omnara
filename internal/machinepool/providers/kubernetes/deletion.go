package kubernetes

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"
)

const (
	deletionPollInterval      = 200 * time.Millisecond
	maxDeleteConflictAttempts = 3
)

type resourceDeletion struct {
	uid     string
	inspect func(context.Context) (objectMeta, bool, error)
	remove  func(context.Context, objectMeta) error
}

func (p *provider) deleteResources(
	ctx context.Context, name string, labels map[string]string, podUID, secretUID string,
) error {
	pod := resourceDeletion{
		uid: podUID,
		inspect: func(ctx context.Context) (objectMeta, bool, error) {
			current, found, err := p.inspectOwnedPod(ctx, name, labels)
			return current.Metadata, found, err
		},
		remove: p.api.DeletePod,
	}
	podErr := pod.request(ctx)
	if podErr != nil && !errors.Is(podErr, errNotThisMachine) {
		return podErr
	}

	var owner objectMeta
	if podErr == nil {
		owner = objectMeta{Name: name, UID: pod.uid}
	}
	secretName := name + secretNameSuffix
	secret := resourceDeletion{
		uid: secretUID,
		inspect: func(ctx context.Context) (objectMeta, bool, error) {
			return p.inspectOwnedSecret(ctx, secretName, labels, owner)
		},
		remove: p.api.DeleteSecret,
	}
	if err := secret.request(ctx); err != nil {
		return errors.Join(podErr, err)
	}
	if podErr == nil {
		if err := pod.wait(ctx, "pod", name); err != nil {
			return err
		}
	}
	return errors.Join(podErr, secret.wait(ctx, "secret", secretName))
}

func (d *resourceDeletion) current(ctx context.Context) (objectMeta, bool, error) {
	meta, found, err := d.inspect(ctx)
	if err != nil || !found {
		return objectMeta{}, false, err
	}
	if d.uid != "" && meta.UID != d.uid {
		return objectMeta{}, false, fmt.Errorf("kubernetes resource %q changed UID", meta.Name)
	}
	d.uid = meta.UID
	return meta, true, nil
}

func (d *resourceDeletion) request(ctx context.Context) error {
	var conflict error
	for attempt := 1; ; attempt++ {
		meta, found, err := d.current(ctx)
		if err != nil {
			return errors.Join(conflict, err)
		}
		if !found || meta.DeletionTimestamp != "" {
			return nil
		}
		deleteErr := d.remove(ctx, meta)
		if deleteErr == nil || ctx.Err() != nil {
			return deleteErr
		}
		var failure apiError
		if !errors.As(deleteErr, &failure) {
			return d.checkAmbiguousDelete(ctx, deleteErr)
		}
		if failure.StatusCode != http.StatusConflict || attempt >= maxDeleteConflictAttempts {
			return deleteErr
		}
		conflict = deleteErr
	}
}

func (d *resourceDeletion) checkAmbiguousDelete(ctx context.Context, deleteErr error) error {
	meta, found, err := d.current(ctx)
	if err != nil {
		return errors.Join(deleteErr, err)
	}
	if !found || meta.DeletionTimestamp != "" {
		return nil
	}
	return deleteErr
}

func (d *resourceDeletion) wait(ctx context.Context, kind, name string) error {
	if d.uid == "" {
		return nil
	}
	for {
		_, found, err := d.current(ctx)
		if err != nil || !found {
			return err
		}
		select {
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return fmt.Errorf("kubernetes %s %q is still terminating: %w", kind, name, ctx.Err())
			}
			return ctx.Err()
		case <-time.After(deletionPollInterval):
		}
	}
}
