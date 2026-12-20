package controllers

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"quotation/models"
	"quotation/services"

	"github.com/gin-gonic/gin"
	"github.com/jung-kurt/gofpdf"
)

var pdfColorPattern = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)

type QuotationController struct {
	service   services.QuotationService
	templates services.QuotationTemplateService
}

func NewQuotationController(service services.QuotationService, templates services.QuotationTemplateService) *QuotationController {
	return &QuotationController{service: service, templates: templates}
}

type quotationItemRequest struct {
	Description string   `json:"description" binding:"required,max=255"`
	Quantity    float64  `json:"quantity" binding:"required,gt=0"`
	UnitPrice   *float64 `json:"unit_price" binding:"required,gte=0"`
}

type quotationRequest struct {
	CustomerID uint                   `json:"customer_id" binding:"required"`
	TemplateID *uint                  `json:"template_id"`
	TaxRate    float64                `json:"tax_rate" binding:"gte=0,lte=100"`
	Notes      string                 `json:"notes" binding:"max=5000"`
	ValidUntil *time.Time             `json:"valid_until"`
	Items      []quotationItemRequest `json:"items" binding:"required,min=1,dive"`
}

type statusRequest struct {
	Status string `json:"status" binding:"required"`
}

func (r quotationRequest) input(user *models.User) services.QuotationInput {
	items := make([]services.QuotationItemInput, 0, len(r.Items))
	for _, item := range r.Items {
		items = append(items, services.QuotationItemInput{
			Description: item.Description, Quantity: item.Quantity, UnitPrice: *item.UnitPrice,
		})
	}
	return services.QuotationInput{
		CustomerID: r.CustomerID, TemplateID: r.TemplateID, Requester: user, TaxRate: r.TaxRate, Notes: r.Notes,
		ValidUntil: r.ValidUntil, Items: items,
	}
}

func (h *QuotationController) Create(c *gin.Context) {
	user, ok := currentUser(c)
	if !ok {
		writeError(c, http.StatusUnauthorized, "authentication required")
		return
	}
	var request quotationRequest
	if err := c.ShouldBindJSON(&request); err != nil {
		writeError(c, http.StatusBadRequest, "invalid quotation data")
		return
	}
	quotation, err := h.service.Create(c.Request.Context(), request.input(user))
	if err != nil {
		handleServiceError(c, err)
		return
	}
	c.JSON(http.StatusCreated, gin.H{"data": quotation})
}

func (h *QuotationController) List(c *gin.Context) {
	page, pageSize, ok := pagination(c)
	if !ok {
		return
	}
	quotations, total, err := h.service.List(c.Request.Context(), c.Query("search"), c.Query("status"), page, pageSize)
	if err != nil {
		handleServiceError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": quotations, "meta": gin.H{"page": page, "page_size": pageSize, "total": total}})
}

func (h *QuotationController) Dashboard(c *gin.Context) {
	stats, err := h.service.Stats(c.Request.Context())
	if err != nil {
		handleServiceError(c, err)
		return
	}
	recent, _, err := h.service.List(c.Request.Context(), "", "", 1, 5)
	if err != nil {
		handleServiceError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{"stats": stats, "recent_quotations": recent}})
}

func (h *QuotationController) Get(c *gin.Context) {
	id, ok := parseID(c)
	if !ok {
		return
	}
	quotation, err := h.service.Get(c.Request.Context(), id)
	if err != nil {
		handleServiceError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": quotation})
}

func (h *QuotationController) Update(c *gin.Context) {
	id, ok := parseID(c)
	if !ok {
		return
	}
	user, ok := currentUser(c)
	if !ok {
		writeError(c, http.StatusUnauthorized, "authentication required")
		return
	}
	var request quotationRequest
	if err := c.ShouldBindJSON(&request); err != nil {
		writeError(c, http.StatusBadRequest, "invalid quotation data")
		return
	}
	quotation, err := h.service.Update(c.Request.Context(), id, request.input(user))
	if err != nil {
		handleServiceError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": quotation})
}

func (h *QuotationController) UpdateStatus(c *gin.Context) {
	id, ok := parseID(c)
	if !ok {
		return
	}
	user, ok := currentUser(c)
	if !ok {
		writeError(c, http.StatusUnauthorized, "authentication required")
		return
	}
	var request statusRequest
	if err := c.ShouldBindJSON(&request); err != nil {
		writeError(c, http.StatusBadRequest, "invalid status")
		return
	}
	if user.Role == models.RoleManager &&
		request.Status != models.StatusAccepted && request.Status != models.StatusRejected {
		writeError(c, http.StatusForbidden, "managers may only approve or reject quotations")
		return
	}
	if user.Role == models.RoleManager {
		quotation, err := h.service.Get(c.Request.Context(), id)
		if err != nil {
			handleServiceError(c, err)
			return
		}
		if quotation.Status != models.StatusDraft && quotation.Status != models.StatusSent {
			writeError(c, http.StatusConflict, "only pending quotations can be approved or rejected")
			return
		}
	}
	quotation, err := h.service.UpdateStatus(c.Request.Context(), id, request.Status)
	if err != nil {
		handleServiceError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"data": quotation})
}

func (h *QuotationController) Delete(c *gin.Context) {
	id, ok := parseID(c)
	if !ok {
		return
	}
	if err := h.service.Delete(c.Request.Context(), id); err != nil {
		handleServiceError(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

func (h *QuotationController) PDF(c *gin.Context) {
	id, ok := parseID(c)
	if !ok {
		return
	}
	quotation, err := h.service.Get(c.Request.Context(), id)
	if err != nil {
		handleServiceError(c, err)
		return
	}
	var snapshot models.QuotationTemplateSnapshot
	if len(quotation.TemplateSnapshot) > 0 {
		if err := json.Unmarshal(quotation.TemplateSnapshot, &snapshot); err != nil {
			handleServiceError(c, fmt.Errorf("decode quotation template snapshot: %w", err))
			return
		}
	}
	var logoData []byte
	if snapshot.LogoURL != "" {
		filename, ok := strings.CutPrefix(snapshot.LogoURL, "/api/v1/template-logos/")
		if !ok {
			handleServiceError(c, fmt.Errorf("invalid quotation template logo URL"))
			return
		}
		if h.templates == nil {
			handleServiceError(c, fmt.Errorf("quotation template service is unavailable"))
			return
		}
		logoData, _, err = h.templates.ReadLogoAsset(c.Request.Context(), filename)
		if err != nil {
			handleServiceError(c, fmt.Errorf("read quotation template logo: %w", err))
			return
		}
	}
	data, err := quotationPDF(quotation, snapshot, logoData)
	if err != nil {
		handleServiceError(c, err)
		return
	}
	c.Header("Content-Type", "application/pdf")
	c.Header("Content-Disposition", fmt.Sprintf(`attachment; filename="%s.pdf"`, quotation.Number))
	c.Data(http.StatusOK, "application/pdf", data)
}

func quotationPDF(quotation *models.Quotation, snapshot models.QuotationTemplateSnapshot, logoData []byte) ([]byte, error) {
	if snapshot.LogoURL != "" && len(logoData) == 0 {
		return nil, fmt.Errorf("read quotation template logo: empty image")
	}
	settings := snapshot.Settings
	orientation := "P"
	if settings.Layout == "landscape" {
		orientation = "L"
	}
	font := settings.FontFamily
	if font == "" {
		font = "Arial"
	}
	pdf := gofpdf.New(orientation, "mm", "A4", "")
	pdf.SetMargins(15, 16, 15)
	pdf.SetAutoPageBreak(true, 22)
	primary := parsePDFColor(settings.PrimaryColor, [3]int{38, 74, 115})
	accent := parsePDFColor(settings.AccentColor, [3]int{214, 169, 75})
	pdf.SetFooterFunc(func() {
		if settings.FooterText == "" {
			return
		}
		pdf.SetY(-15)
		pdf.SetFont(font, "", 8)
		pdf.SetTextColor(110, 118, 130)
		pdf.CellFormat(0, 7, settings.FooterText, "", 0, "C", false, 0, "")
	})
	pdf.AddPage()
	pageWidth, pageHeight := pdf.GetPageSize()
	brandX := 15.0
	logoHeight := 0.0
	if len(logoData) > 0 {
		imageType := "PNG"
		if snapshot.LogoContentType == "image/jpeg" {
			imageType = "JPG"
		}
		options := gofpdf.ImageOptions{ImageType: imageType, ReadDpi: true}
		info := pdf.RegisterImageOptionsReader(snapshot.LogoURL, options, bytes.NewReader(logoData))
		if err := pdf.Error(); err != nil {
			return nil, fmt.Errorf("read quotation template logo: %w", err)
		}
		if info == nil || info.Width() <= 0 || info.Height() <= 0 {
			return nil, fmt.Errorf("read quotation template logo: invalid image dimensions")
		}
		width, height := info.Extent()
		scale := math.Min(30/width, 20/height)
		logoHeight = height * scale
		pdf.ImageOptions(snapshot.LogoURL, 15, 16, width*scale, logoHeight, false, options, 0, "")
		brandX = 50
	}
	pdf.SetTextColor(primary[0], primary[1], primary[2])
	pdf.SetXY(brandX, 16)
	if snapshot.CompanyName != "" {
		pdf.SetFont(font, "B", 13)
		pdf.MultiCell(pageWidth-brandX-15, 6, snapshot.CompanyName, "", "L", false)
	}
	pdf.SetTextColor(110, 125, 145)
	pdf.SetFont(font, "", 9)
	for _, line := range []string{settings.CompanyAddress, settings.CompanyEmail, settings.CompanyPhone} {
		if strings.TrimSpace(line) != "" {
			pdf.SetX(brandX)
			pdf.MultiCell(pageWidth-brandX-15, 5, line, "", "L", false)
		}
	}
	headerEnd := math.Max(pdf.GetY(), 16+logoHeight)
	pdf.SetDrawColor(primary[0], primary[1], primary[2])
	pdf.SetLineWidth(.6)
	pdf.Line(15, headerEnd+5, pageWidth-15, headerEnd+5)
	pdf.SetLineWidth(.2)
	titleY := headerEnd + 11
	pdf.SetXY(15, titleY)
	pdf.SetTextColor(primary[0], primary[1], primary[2])
	pdf.SetFont(font, "B", 18)
	title := settings.HeaderTitle
	if title == "" {
		title = "Quotation"
	}
	pdf.MultiCell(pageWidth-95, 8, strings.ToUpper(title), "", "L", false)
	if settings.HeaderText != "" {
		pdf.SetTextColor(110, 125, 145)
		pdf.SetFont(font, "", 9)
		pdf.MultiCell(pageWidth-95, 5, settings.HeaderText, "", "L", false)
	}
	titleEnd := pdf.GetY()
	pdf.SetXY(pageWidth-80, titleY)
	pdf.SetTextColor(110, 125, 145)
	pdf.SetFont(font, "", 9)
	pdf.CellFormat(65, 5, quotation.Number, "", 1, "R", false, 0, "")
	pdf.SetX(pageWidth - 80)
	pdf.CellFormat(65, 5, "Issued "+quotation.CreatedAt.Format("02 Jan 2006"), "", 1, "R", false, 0, "")
	if quotation.ValidUntil != nil {
		pdf.SetX(pageWidth - 80)
		pdf.CellFormat(65, 5, "Valid until "+quotation.ValidUntil.Format("02 Jan 2006"), "", 1, "R", false, 0, "")
	}
	pdf.SetY(math.Max(titleEnd, pdf.GetY()) + 8)
	pdf.SetTextColor(110, 125, 145)
	pdf.SetFont(font, "B", 8)
	pdf.Cell(0, 5, "PREPARED FOR")
	pdf.Ln(5)
	pdf.SetTextColor(38, 45, 57)
	pdf.SetFont(font, "B", 10)
	pdf.MultiCell(0, 6, quotation.Customer.Name, "", "L", false)
	pdf.SetTextColor(110, 125, 145)
	pdf.SetFont(font, "", 9)
	var contactParts []string
	for _, part := range []string{quotation.Customer.Email, quotation.Customer.Phone} {
		if strings.TrimSpace(part) != "" {
			contactParts = append(contactParts, part)
		}
	}
	contact := strings.Join(contactParts, " | ")
	for _, line := range []string{contact, quotation.Customer.Address} {
		if strings.TrimSpace(line) != "" {
			pdf.MultiCell(0, 5, line, "", "L", false)
		}
	}
	pdf.Ln(6)

	widths := [4]float64{80, 25, 35, 40}
	if orientation == "L" {
		widths = [4]float64{127, 35, 50, 55}
	}
	drawTableHeader := func() {
		pdf.SetFillColor(primary[0], primary[1], primary[2])
		pdf.SetTextColor(255, 255, 255)
		pdf.SetFont(font, "B", 9)
		for i, heading := range []string{"Description", "Qty", "Unit price", "Total"} {
			align := "R"
			if i == 0 {
				align = "L"
			}
			pdf.CellFormat(widths[i], 9, heading, "", 0, align, true, 0, "")
		}
		pdf.Ln(-1)
		pdf.SetTextColor(38, 45, 57)
		pdf.SetFont(font, "", 9)
	}
	if pdf.GetY()+17 > pageHeight-22 {
		pdf.AddPage()
	}
	drawTableHeader()
	for _, item := range quotation.Items {
		lines := pdf.SplitLines([]byte(item.Description), widths[0]-2)
		rowHeight := math.Max(8, float64(len(lines))*5)
		if pdf.GetY()+rowHeight > pageHeight-22 {
			pdf.AddPage()
			drawTableHeader()
		}
		x, y := pdf.GetXY()
		pdf.SetDrawColor(225, 230, 238)
		pdf.MultiCell(widths[0], 5, item.Description, "", "L", false)
		pdf.SetXY(x+widths[0], y)
		pdf.CellFormat(widths[1], rowHeight, fmt.Sprintf("%.2f", item.Quantity), "B", 0, "R", false, 0, "")
		pdf.CellFormat(widths[2], rowHeight, fmt.Sprintf("%.2f", item.UnitPrice), "B", 0, "R", false, 0, "")
		pdf.CellFormat(widths[3], rowHeight, fmt.Sprintf("%.2f", item.LineTotal), "B", 1, "R", false, 0, "")
		pdf.Line(x, y+rowHeight, x+widths[0], y+rowHeight)
	}
	pdf.Ln(4)
	labelWidth := widths[0] + widths[1] + widths[2]
	pdf.SetTextColor(38, 45, 57)
	pdf.SetFont(font, "", 9)
	pdf.CellFormat(labelWidth, 7, "Subtotal", "", 0, "R", false, 0, "")
	pdf.CellFormat(widths[3], 7, fmt.Sprintf("%.2f", quotation.Subtotal), "", 1, "R", false, 0, "")
	pdf.CellFormat(labelWidth, 7, fmt.Sprintf("Tax (%.2f%%)", quotation.TaxRate), "", 0, "R", false, 0, "")
	pdf.CellFormat(widths[3], 7, fmt.Sprintf("%.2f", quotation.TaxAmount), "", 1, "R", false, 0, "")
	pdf.SetDrawColor(accent[0], accent[1], accent[2])
	pdf.Line(15+labelWidth-45, pdf.GetY(), pageWidth-15, pdf.GetY())
	pdf.SetTextColor(primary[0], primary[1], primary[2])
	pdf.SetFont(font, "B", 10)
	pdf.CellFormat(labelWidth, 9, "Grand total", "", 0, "R", false, 0, "")
	pdf.CellFormat(widths[3], 9, fmt.Sprintf("%.2f", quotation.GrandTotal), "", 1, "R", false, 0, "")
	pdf.SetTextColor(38, 45, 57)
	pdf.SetFont(font, "", 9)
	for _, section := range []struct{ title, body string }{
		{"Notes", quotation.Notes},
		{"Payment details", settings.PaymentDetails},
		{"Terms and conditions", settings.Terms},
	} {
		if section.body == "" {
			continue
		}
		pdf.Ln(6)
		pdf.SetFont(font, "B", 10)
		pdf.Cell(0, 7, section.title)
		pdf.Ln(7)
		pdf.SetFont(font, "", 9)
		pdf.MultiCell(0, 5, section.body, "", "L", false)
	}
	if settings.SignatureLabel != "" {
		pdf.Ln(12)
		pdf.SetDrawColor(120, 130, 145)
		pdf.Line(15, pdf.GetY(), 85, pdf.GetY())
		pdf.Ln(2)
		pdf.Cell(85, 7, settings.SignatureLabel)
	}

	var buffer bytes.Buffer
	if err := pdf.Output(&buffer); err != nil {
		return nil, err
	}
	return buffer.Bytes(), nil
}

func parsePDFColor(value string, fallback [3]int) [3]int {
	if !pdfColorPattern.MatchString(value) {
		return fallback
	}
	red, _ := strconv.ParseInt(value[1:3], 16, 32)
	green, _ := strconv.ParseInt(value[3:5], 16, 32)
	blue, _ := strconv.ParseInt(value[5:7], 16, 32)
	return [3]int{int(red), int(green), int(blue)}
}
