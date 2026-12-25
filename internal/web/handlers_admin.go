package web

import (
	"errors"
	"net/http"
	"strings"

	"norisk/internal/storage"
)

type adminUsersPageData struct {
	basePageData
	Users        []storage.User
	CurrentUID   int64
	FlashMessage string
	ErrorMessage string
	UsernameIn   string
	DisplayIn    string
	RoleIn       string
}

type adminAuditPageData struct {
	basePageData
	Entries []storage.AuditEntry
}

func (s *Server) handleAdminUsersGet(w http.ResponseWriter, r *http.Request) {
	sess, _ := SessionFromContext(r.Context())
	users, err := storage.ListUsers(r.Context(), s.db)
	if err != nil {
		s.logger.Error("list users failed", "err", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	var flash string
	switch strings.TrimSpace(r.URL.Query().Get("ok")) {
	case "created":
		flash = "Пользователь создан."
	case "role_updated":
		flash = "Роль пользователя обновлена, активные сессии пользователя отозваны."
	case "toggled":
		flash = "Статус активности пользователя обновлён."
	}

	s.renderPage(w, http.StatusOK, "admin_users.html", adminUsersPageData{
		basePageData: s.baseDataWithSidebarDB(r.Context(), s.db, sess, "Пользователи и роли", "admin-users"),
		Users:        users,
		CurrentUID:   sess.UserID,
		FlashMessage: flash,
		RoleIn:       storage.RoleOperator,
	})
}

func (s *Server) handleAdminUsersPost(w http.ResponseWriter, r *http.Request) {
	sess, _ := SessionFromContext(r.Context())
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}

	username := strings.TrimSpace(r.PostFormValue("username"))
	displayName := strings.TrimSpace(r.PostFormValue("display_name"))
	role := strings.TrimSpace(r.PostFormValue("role"))
	password := r.PostFormValue("password")

	u, err := storage.CreateUser(r.Context(), s.db, storage.CreateUserParams{
		Username:    username,
		DisplayName: displayName,
		Role:        role,
		Password:    password,
	})
	if err != nil {
		status := http.StatusUnprocessableEntity
		errMsg := "Не удалось создать пользователя."
		switch {
		case errors.Is(err, storage.ErrInvalidUsername):
			errMsg = "Укажите корректный логин (от 1 до 64 символов)."
		case errors.Is(err, storage.ErrInvalidRole):
			errMsg = "Выберите корректную роль (owner, senior_operator, operator)."
		case errors.Is(err, storage.ErrWeakPassword):
			errMsg = "Пароль должен содержать не менее 10 символов."
		case errors.Is(err, storage.ErrUserExists):
			status = http.StatusConflict
			errMsg = "Пользователь с таким логином уже существует."
		default:
			s.logger.Error("create user failed", "err", err)
			http.Error(w, "Internal Server Error", http.StatusInternalServerError)
			return
		}
		users, listErr := storage.ListUsers(r.Context(), s.db)
		if listErr != nil {
			http.Error(w, "Internal Server Error", http.StatusInternalServerError)
			return
		}
		s.renderPage(w, status, "admin_users.html", adminUsersPageData{
			basePageData: s.baseDataWithSidebarDB(r.Context(), s.db, sess, "Пользователи и роли", "admin-users"),
			Users:        users,
			CurrentUID:   sess.UserID,
			ErrorMessage: errMsg,
			UsernameIn:   username,
			DisplayIn:    displayName,
			RoleIn:       role,
		})
		return
	}

	s.recordAudit(r.Context(), sess, "user_created", nil, map[string]any{
		"target_user_id": u.ID,
		"role":           u.Role,
		"action":         "web_create",
	})
	http.Redirect(w, r, "/admin/users?ok=created", http.StatusSeeOther)
}

func (s *Server) handleAdminUserRolePost(w http.ResponseWriter, r *http.Request) {
	sess, _ := SessionFromContext(r.Context())
	targetID, ok := parsePositiveID(r.PathValue("id"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}
	newRole := strings.TrimSpace(r.PostFormValue("role"))
	if !storage.IsValidRole(newRole) {
		s.renderAdminUsersError(w, r, sess, http.StatusUnprocessableEntity, "Недопустимая роль.")
		return
	}

	target, err := storage.GetUserByID(r.Context(), s.db, targetID)
	if err != nil {
		if errors.Is(err, storage.ErrUserNotFound) {
			http.NotFound(w, r)
			return
		}
		s.logger.Error("get user for role update failed", "err", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	if target.ID == sess.UserID && newRole != storage.RoleOwner {
		s.renderAdminUsersError(w, r, sess, http.StatusConflict, "Нельзя понизить собственную роль владельца.")
		return
	}
	if target.IsActive && target.Role == storage.RoleOwner && newRole != storage.RoleOwner {
		owners, err := storage.CountActiveOwners(r.Context(), s.db)
		if err != nil {
			http.Error(w, "Internal Server Error", http.StatusInternalServerError)
			return
		}
		if owners <= 1 {
			s.renderAdminUsersError(w, r, sess, http.StatusConflict, "Нельзя изменить роль последнего активного владельца.")
			return
		}
	}

	if err := storage.SetUserRole(r.Context(), s.db, targetID, newRole); err != nil {
		if errors.Is(err, storage.ErrUserNotFound) {
			http.NotFound(w, r)
			return
		}
		if errors.Is(err, storage.ErrLastActiveOwner) {
			s.renderAdminUsersError(w, r, sess, http.StatusConflict, "Нельзя изменить роль последнего активного владельца.")
			return
		}
		s.logger.Error("set user role failed", "err", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	s.recordAudit(r.Context(), sess, "user_updated", nil, map[string]any{
		"target_user_id": targetID,
		"role":           newRole,
		"action":         "web_set_role",
	})
	http.Redirect(w, r, "/admin/users?ok=role_updated", http.StatusSeeOther)
}

func (s *Server) handleAdminUserTogglePost(w http.ResponseWriter, r *http.Request) {
	sess, _ := SessionFromContext(r.Context())
	targetID, ok := parsePositiveID(r.PathValue("id"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}

	target, err := storage.GetUserByID(r.Context(), s.db, targetID)
	if err != nil {
		if errors.Is(err, storage.ErrUserNotFound) {
			http.NotFound(w, r)
			return
		}
		s.logger.Error("get user for toggle failed", "err", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	nextActive := !target.IsActive
	if !nextActive && target.ID == sess.UserID {
		s.renderAdminUsersError(w, r, sess, http.StatusConflict, "Нельзя отключить собственную учётную запись.")
		return
	}
	if !nextActive && target.Role == storage.RoleOwner {
		owners, err := storage.CountActiveOwners(r.Context(), s.db)
		if err != nil {
			http.Error(w, "Internal Server Error", http.StatusInternalServerError)
			return
		}
		if owners <= 1 {
			s.renderAdminUsersError(w, r, sess, http.StatusConflict, "Нельзя отключить последнего активного владельца.")
			return
		}
	}

	if err := storage.SetUserActive(r.Context(), s.db, targetID, nextActive); err != nil {
		if errors.Is(err, storage.ErrUserNotFound) {
			http.NotFound(w, r)
			return
		}
		if errors.Is(err, storage.ErrLastActiveOwner) {
			s.renderAdminUsersError(w, r, sess, http.StatusConflict, "Нельзя отключить последнего активного владельца.")
			return
		}
		s.logger.Error("toggle user active failed", "err", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	evType := "user_updated"
	action := "web_enable"
	if !nextActive {
		evType = "user_disabled"
		action = "web_disable"
	}
	s.recordAudit(r.Context(), sess, evType, nil, map[string]any{
		"target_user_id": targetID,
		"is_active":      nextActive,
		"action":         action,
	})
	http.Redirect(w, r, "/admin/users?ok=toggled", http.StatusSeeOther)
}

func (s *Server) renderAdminUsersError(w http.ResponseWriter, r *http.Request, sess Session, status int, msg string) {
	users, err := storage.ListUsers(r.Context(), s.db)
	if err != nil {
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}
	s.renderPage(w, status, "admin_users.html", adminUsersPageData{
		basePageData: s.baseDataWithSidebarDB(r.Context(), s.db, sess, "Пользователи и роли", "admin-users"),
		Users:        users,
		CurrentUID:   sess.UserID,
		ErrorMessage: msg,
		RoleIn:       storage.RoleOperator,
	})
}

func (s *Server) handleAdminAuditGet(w http.ResponseWriter, r *http.Request) {
	sess, _ := SessionFromContext(r.Context())
	entries, err := storage.ListAuditLog(r.Context(), s.db, 200)
	if err != nil {
		s.logger.Error("list audit_log failed", "err", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}
	s.renderPage(w, http.StatusOK, "admin_audit.html", adminAuditPageData{
		basePageData: s.baseDataWithSidebarDB(r.Context(), s.db, sess, "Журнал аудита", "admin-audit"),
		Entries:      entries,
	})
}
