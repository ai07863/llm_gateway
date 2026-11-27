package api

import (
	"errors"
	"io"
	"log"
	"net/http"

	"github.com/gin-gonic/gin"

	"llm-gateway/internal/proxy"
	"llm-gateway/internal/usage"
)

func registerAdmin(v1 *gin.RouterGroup, repo usage.Repo, streamRouter *proxy.StreamRouter) {
	v1.GET("/admin/usage", func(c *gin.Context) {
		records, err := repo.List(c.Request.Context(), 100)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": gin.H{"message": err.Error()}})
			return
		}
		month, _ := repo.MonthlyCost(c.Request.Context(), usage.CurrentMonth())
		saved, _ := repo.MonthlySaved(c.Request.Context(), usage.CurrentMonth())
		c.JSON(http.StatusOK, gin.H{"month_cost": month, "month_saved": saved, "records": records})
	})

	v1.GET("/admin/breakers", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"breakers": streamRouter.BreakerSnapshot()})
	})

	// Resetting is an operator action for after an upstream has been repaired:
	// it clears the failure count and admits traffic immediately instead of
	// waiting for the cooldown probe. Empty filters reset every circuit.
	v1.POST("/admin/breakers/reset", func(c *gin.Context) {
		var req struct {
			Protocol string `json:"protocol"`
			Provider string `json:"provider"`
		}
		if err := c.ShouldBindJSON(&req); err != nil && !errors.Is(err, io.EOF) {
			c.JSON(http.StatusBadRequest, gin.H{"error": gin.H{"message": "invalid JSON body"}})
			return
		}
		reset := streamRouter.ResetBreakers(req.Protocol, req.Provider)
		log.Printf("admin reset %d stream breaker(s): protocol=%q provider=%q", reset, req.Protocol, req.Provider)
		c.JSON(http.StatusOK, gin.H{"reset": reset})
	})
}
