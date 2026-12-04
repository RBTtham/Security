package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"time"

	_ "github.com/lib/pq"
)

// โครงสร้าง Error กลางที่ปลอดภัย (ไม่มีชื่อตาราง หรือ SQL Error หลุดออกไป)
type SafeErrorResponse struct {
	Error     string `json:"error"`
	RequestID string `json:"request_id"`
}

func writeSafeError(w http.ResponseWriter, statusCode int, publicMsg string, requestID string, internalErr error) {
	// 1. บันทึก Error จริงของ SQL/DB ไว้ดูใน Server Log ภายในเท่านั้น
	if internalErr != nil {
		log.Printf("[ERROR] req_id=%s status=%d internal_err=%v\n", requestID, statusCode, internalErr)
	}

	// 2. ส่งเฉพาะข้อความปลอดภัยกลับไปให้ผู้ใช้
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	_ = json.NewEncoder(w).Encode(SafeErrorResponse{
		Error:     publicMsg,
		RequestID: requestID,
	})
}

// Handler สำหรับจ่ายบิล: POST /api/v1/bills/{id}/pay
func PayBillHandler(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		requestID := r.Header.Get("X-Request-ID")
		if requestID == "" {
			requestID = fmt.Sprintf("req-%d", time.Now().UnixNano())
		}

		// สมมติค่าที่ได้จาก JWT Claims Middleware
		tenantID := int64(1)
		actorUserID := int64(101)
		actorRole := "cashier"

		// รับ bill_id จาก Path (Go 1.22+)
		billIDStr := r.PathValue("id")
		billID, err := strconv.ParseInt(billIDStr, 10, 64)
		if err != nil {
			writeSafeError(w, http.StatusBadRequest, "รหัสบิลไม่ถูกต้อง", requestID, err)
			return
		}

		// เริ่ม Transaction (จ่ายบิล + บันทึก Audit Log ต้องสำเร็จพร้อมกัน)
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			writeSafeError(w, http.StatusInternalServerError, "ระบบขัดข้องชั่วคราว กรุณาลองใหม่อีกครั้ง", requestID, err)
			return
		}
		defer tx.Rollback()

		// 1. ตรวจสอบและอัปเดตสถานะบิล (ป้องกันจ่ายซ้ำ และเช็ก tenant_id ป้องกัน IDOR)
		var amount float64
		updateQuery := `
			UPDATE bills 
			SET status = 'paid', paid_at = NOW() 
			WHERE id = $1 AND tenant_id = $2 AND status = 'unpaid'
			RETURNING amount
		`
		err = tx.QueryRowContext(ctx, updateQuery, billID, tenantID).Scan(&amount)
		if err == sql.ErrNoRows {
			writeSafeError(w, http.StatusNotFound, "ไม่พบบิลที่รอชำระ หรือบิลนี้ถูกชำระไปแล้ว", requestID, err)
			return
		}
		if err != nil {
			// หาก SQL พังตรงนี้ จะตอบ 500 โดยไม่หลุดชื่อตาราง bills ออกไป
			writeSafeError(w, http.StatusInternalServerError, "ไม่สามารถดำเนินการชำระเงินได้ กรุณาติดต่อผู้ดูแลระบบ", requestID, err)
			return
		}

		// 2. เตรียมข้อมูล changes (JSONB)
		changesPayload, _ := json.Marshal(map[string]any{
			"before": map[string]any{"status": "unpaid"},
			"after":  map[string]any{"status": "paid", "amount": amount},
		})

		// 3. บันทึกลงตาราง audit_logs (ใครจ่าย, บิลไหน, เมื่อไร)
		auditQuery := `
			INSERT INTO audit_logs (
				tenant_id, actor_user_id, actor_role, action, 
				resource_type, resource_id, result, changes, request_id
			) VALUES ($1, $2, $3, 'bill.pay', 'bill', $4, 'success', $5, $6)
		`
		_, err = tx.ExecContext(ctx, auditQuery,
			tenantID,
			actorUserID,
			actorRole,
			strconv.FormatInt(billID, 10),
			changesPayload,
			requestID,
		)
		if err != nil {
			// หากบันทึก audit_logs พัง (เช่น สิทธิ์ผิด หรือชื่อคอลัมน์ผิด) จะตอบ 500 และ Rollback การจ่ายบิลทันที
			writeSafeError(w, http.StatusInternalServerError, "ไม่สามารถบันทึกข้อมูลรายการได้ กรุณาลองใหม่", requestID, err)
			return
		}

		// ยืนยัน Transaction ทั้งหมด
		if err := tx.Commit(); err != nil {
			writeSafeError(w, http.StatusInternalServerError, "ระบบขัดข้องในการยืนยันรายการ", requestID, err)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"message":    "ชำระค่าน้ำเรียบร้อยแล้ว",
			"bill_id":    billID,
			"request_id": requestID,
		})
	}
}
func main() {
	// 1. เชื่อมต่อฐานข้อมูลด้วย water_api_user (ตามสิทธิ์ที่ตั้งค่าไว้ใน DBeaver)
	// หมายเหตุ: หากฐานข้อมูลใน DBeaver ชื่อ waterbill หรือ water_db ให้แก้ชื่อท้าย URL ให้ตรงกัน
	connStr := "postgres://water_api_user:StrongPassword123!@localhost:5432/water_db?sslmode=disable"
	db, err := sql.Open("postgres", connStr)
	if err != nil {
		log.Fatalf("เชื่อมต่อฐานข้อมูลไม่สำเร็จ: %v", err)
	}
	defer db.Close()

	if err := db.Ping(); err != nil {
		log.Fatalf("ไม่สามารถ Ping ฐานข้อมูลได้: %v", err)
	}
	log.Println("เชื่อมต่อ PostgreSQL (water_api_user) สำเร็จ!")

	// 2. กำหนด Route สำหรับจ่ายบิล (Go 1.22+)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/bills/{id}/pay", PayBillHandler(db))

	// 3. เริ่มรันเซิร์ฟเวอร์ที่พอร์ต 8080
	log.Println("Server กำลังรันที่ http://localhost:8080")
	if err := http.ListenAndServe(":8080", mux); err != nil {
		log.Fatal(err)
	}
}
