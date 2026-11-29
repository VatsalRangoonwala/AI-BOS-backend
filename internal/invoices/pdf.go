package invoices

import (
	"bytes"
	"fmt"
	"strings"
)

// RenderInvoicePDF generates a valid single-page PDF 1.4 invoice from the persisted invoice snapshot.
func RenderInvoicePDF(inv *Invoice, biz BusinessSnapshot) ([]byte, error) {
	var stream strings.Builder

	y := 760
	drawText := func(x, size int, font, text string) {
		fmt.Fprintf(&stream, "BT /%s %d Tf %d %d Td (%s) Tj ET\n", font, size, x, y, escapePDFText(text))
	}
	drawRule := func(yPos int) {
		fmt.Fprintf(&stream, "0.85 0.87 0.90 RG 0.7 w 48 %d m 564 %d l S 0 0 0 RG\n", yPos, yPos)
	}

	// Header
	drawText(48, 18, "F2", biz.Name)
	drawText(420, 18, "F2", "INVOICE")
	y -= 18
	if biz.LegalName != nil && *biz.LegalName != "" && *biz.LegalName != biz.Name {
		drawText(48, 9, "F1", *biz.LegalName)
	}
	drawText(420, 12, "F2", inv.InvoiceNumber)
	y -= 14
	if biz.Address != nil && *biz.Address != "" {
		drawText(48, 9, "F1", truncateText(*biz.Address, 55))
	}
	drawText(420, 9, "F1", fmt.Sprintf("Status: %s", strings.ToUpper(strings.ReplaceAll(string(inv.Status), "_", " "))))
	y -= 14
	if biz.Phone != nil && *biz.Phone != "" {
		drawText(48, 9, "F1", fmt.Sprintf("Phone: %s", *biz.Phone))
	}
	drawText(420, 9, "F1", fmt.Sprintf("Date: %s", inv.InvoiceDate.UTC().Format("2006-01-02")))
	y -= 14
	drawText(420, 9, "F1", fmt.Sprintf("Due:  %s", inv.DueDate.UTC().Format("2006-01-02")))

	y -= 12
	drawRule(y)
	y -= 18

	// Bill To
	drawText(48, 10, "F2", "Bill To:")
	if inv.Reference != nil && *inv.Reference != "" {
		drawText(380, 9, "F1", fmt.Sprintf("Reference: %s", truncateText(*inv.Reference, 28)))
	}
	y -= 14
	customerLabel := "Customer"
	if inv.CustomerName != nil && *inv.CustomerName != "" {
		customerLabel = *inv.CustomerName
	}
	drawText(48, 10, "F1", truncateText(customerLabel, 50))
	if inv.BillingAddress != nil && *inv.BillingAddress != "" {
		y -= 13
		drawText(48, 9, "F1", truncateText(*inv.BillingAddress, 65))
	}

	y -= 20
	drawRule(y)
	y -= 16

	// Line items header
	drawText(48, 9, "F2", "Item")
	drawText(290, 9, "F2", "Qty")
	drawText(345, 9, "F2", "Price")
	drawText(425, 9, "F2", "Discount")
	drawText(495, 9, "F2", "Amount")
	y -= 8
	drawRule(y)
	y -= 15

	maxItems := len(inv.Items)
	truncated := false
	if maxItems > 22 {
		maxItems = 22
		truncated = true
	}

	for i := 0; i < maxItems; i++ {
		item := inv.Items[i]
		drawText(48, 9, "F1", truncateText(fmt.Sprintf("%s (%s)", item.ProductName, item.SKU), 42))
		drawText(290, 9, "F1", fmt.Sprintf("%d %s", item.Quantity, truncateText(item.Unit, 6)))
		drawText(345, 9, "F1", formatMinorMoney(inv.Currency, item.UnitPriceMinor))
		drawText(425, 9, "F1", formatMinorMoney(inv.Currency, item.DiscountMinor))
		drawText(495, 9, "F1", formatMinorMoney(inv.Currency, item.LineTotalMinor))
		y -= 15
	}
	if truncated {
		drawText(48, 8, "F1", fmt.Sprintf("... plus %d additional line items", len(inv.Items)-maxItems))
		y -= 14
	}

	y -= 6
	drawRule(y)
	y -= 18

	// Totals summary
	drawSummaryRow := func(label, val, font string) {
		drawText(360, 10, font, label)
		drawText(485, 10, font, val)
		y -= 15
	}

	drawSummaryRow("Subtotal:", formatMinorMoney(inv.Currency, inv.SubtotalMinor), "F1")
	drawSummaryRow("Discount:", "-"+formatMinorMoney(inv.Currency, inv.DiscountMinor), "F1")
	drawSummaryRow(fmt.Sprintf("Tax (%.2f%%):", float64(inv.TaxRateBasisPoints)/100.0), formatMinorMoney(inv.Currency, inv.TaxAmountMinor), "F1")
	drawSummaryRow("Grand Total:", formatMinorMoney(inv.Currency, inv.TotalMinor), "F2")
	drawSummaryRow("Amount Paid:", formatMinorMoney(inv.Currency, inv.AmountPaidMinor), "F1")
	drawSummaryRow("Balance Due:", formatMinorMoney(inv.Currency, inv.BalanceDueMinor), "F2")

	if inv.Notes != nil && *inv.Notes != "" && y > 80 {
		y -= 10
		drawText(48, 9, "F2", "Notes:")
		y -= 13
		drawText(48, 9, "F1", truncateText(*inv.Notes, 90))
	}

	content := stream.String()

	var pdf bytes.Buffer
	pdf.WriteString("%PDF-1.4\n")
	offsets := make([]int, 6)

	writeObj := func(num int, body string) {
		offsets[num] = pdf.Len()
		fmt.Fprintf(&pdf, "%d 0 obj\n%s\nendobj\n", num, body)
	}

	writeObj(1, "<< /Type /Catalog /Pages 2 0 R >>")
	writeObj(2, "<< /Type /Pages /Kids [3 0 R] /Count 1 >>")
	writeObj(3, "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 4 0 R /F2 5 0 R >> >> /Contents 6 0 R >>")
	writeObj(4, "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>")
	writeObj(5, "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica-Bold >>")

	offsets = append(offsets, pdf.Len())
	fmt.Fprintf(&pdf, "6 0 obj\n<< /Length %d >>\nstream\n%sendstream\nendobj\n", len(content), content)

	xrefOffset := pdf.Len()
	fmt.Fprintf(&pdf, "xref\n0 %d\n", len(offsets))
	pdf.WriteString("0000000000 65535 f \n")
	for i := 1; i < len(offsets); i++ {
		fmt.Fprintf(&pdf, "%010d 00000 n \n", offsets[i])
	}
	fmt.Fprintf(&pdf, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(offsets), xrefOffset)

	return pdf.Bytes(), nil
}

func formatMinorMoney(currency string, minor int64) string {
	sign := ""
	if minor < 0 {
		sign = "-"
		minor = -minor
	}
	whole := minor / 100
	frac := minor % 100
	if currency == "" {
		currency = "INR"
	}
	return fmt.Sprintf("%s%s %d.%02d", sign, currency, whole, frac)
}

func escapePDFText(input string) string {
	var b strings.Builder
	b.Grow(len(input))
	for _, r := range input {
		switch {
		case r == '\\':
			b.WriteString(`\\`)
		case r == '(':
			b.WriteString(`\(`)
		case r == ')':
			b.WriteString(`\)`)
		case r == '\n' || r == '\r' || r == '\t':
			b.WriteByte(' ')
		case r >= 32 && r <= 126:
			b.WriteRune(r)
		case r == '₹':
			b.WriteString("INR ")
		default:
			b.WriteByte('?')
		}
	}
	return b.String()
}

func truncateText(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	if maxLen <= 3 {
		return s[:maxLen]
	}
	return s[:maxLen-3] + "..."
}
