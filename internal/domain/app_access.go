package domain

import "errors"

var (
	ErrOtherManager        = errors.New("app_managed_by_other_manager_app")
	ErrAlreadyCollaborator = errors.New("user_already_collaborator")
	ErrCannotAbandonApp    = errors.New("cannot_abandon_app")
	ErrNotCollaborator     = errors.New("user_not_collaborator")
)
