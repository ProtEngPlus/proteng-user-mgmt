package controllers

import (
	"net/http"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"go.mongodb.org/mongo-driver/bson/primitive"

	"github.com/protengplus/proteng-user-mgmt/internal/metrics"
	"github.com/protengplus/proteng-user-mgmt/models"
	"github.com/protengplus/proteng-user-mgmt/utils"
)

func loginCount(t *testing.T, result string) float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	for _, family := range families {
		if family.GetName() != "proteng_user_mgmt_login_attempts_total" {
			continue
		}
		for _, metric := range family.GetMetric() {
			if hasLabel(metric, "result", result) {
				return metric.GetCounter().GetValue()
			}
		}
	}
	t.Fatalf("login counter has no result %q", result)
	return 0
}

func hasLabel(metric *dto.Metric, name, value string) bool {
	for _, label := range metric.GetLabel() {
		if label.GetName() == name && label.GetValue() == value {
			return true
		}
	}
	return false
}

func TestSignInUserCountsItsResult(t *testing.T) {
	gin.SetMode(gin.TestMode)
	useTestSigningKey(t)

	const password = "Correct-password-1"
	hashed, err := utils.HashPassword(password)
	if err != nil {
		t.Fatalf("hash password: %v", err)
	}
	ac := &AuthController{
		userRepository: &fakeLoginUserRepository{user: &models.User{
			Id:         primitive.NewObjectID(),
			Email:      "a@b.com",
			Password:   hashed,
			Role:       []string{"user"},
			IsVerified: true,
		}},
		refreshTokenRepository: &fakeRefreshTokenRepository{},
		authAttemptRepository:  newFakeAuthAttempts(),
	}
	login := func(email, pass string) int {
		body := `{"email":"` + email + `","password":"` + pass + `","role":"user"}`
		return postLogin(ac.SignInUser, body).Code
	}

	successBefore := loginCount(t, metrics.LoginSuccess)
	failureBefore := loginCount(t, metrics.LoginFailure)

	if code := login("a@b.com", password); code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	if code := login("a@b.com", "wrong"); code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", code)
	}
	if code := postLogin(ac.SignInUser, `not json`).Code; code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", code)
	}

	if got := loginCount(t, metrics.LoginSuccess) - successBefore; got != 1 {
		t.Errorf("success count rose by %v, want 1", got)
	}
	if got := loginCount(t, metrics.LoginFailure) - failureBefore; got != 2 {
		t.Errorf("failure count rose by %v, want 2", got)
	}
}
