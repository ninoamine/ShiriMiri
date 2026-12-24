package web

import (
	"fmt"
	"net/http"
	"net/url"
	"strconv"

	"github.com/ninoamine/shirimiri/internal/paas"
	"github.com/ninoamine/shirimiri/internal/store"
)

func bucketsBase(ctxName, name string) string {
	return paasBase(ctxName, paas.TypeS3) + "/" + url.PathEscape(name) + "/buckets"
}

// bucketsCtx resolves the context and the S3 PaaS named in the URL.
func (u *UI) bucketsCtx(w http.ResponseWriter, r *http.Request) (*store.Context, string) {
	c := u.paasContext(w, r)
	if c == nil {
		return nil, ""
	}
	if r.PathValue("type") != paas.TypeS3 {
		redirect(w, r, paasBase(c.Name, paas.TypeKubernetes), "", "Only S3 services have buckets.")
		return nil, ""
	}
	return c, r.PathValue("paas")
}

func (u *UI) renderBuckets(w http.ResponseWriter, r *http.Request, status int, c *store.Context, name string, v *view) {
	p, err := u.Paas.Get(r.Context(), c.Name, paas.TypeS3, name)
	if err != nil {
		redirect(w, r, paasBase(c.Name, paas.TypeS3), "", "That PaaS does not exist.")
		return
	}
	v.Context, v.Current, v.One, v.PaasType, v.PaasLabel = c, c.Name, p, paas.TypeS3, "S3"
	v.Base, v.BucketsBase = paasBase(c.Name, paas.TypeS3), bucketsBase(c.Name, name)
	bs, err := u.Paas.ListBuckets(r.Context(), c.Name, name)
	if err != nil && v.Err == "" {
		v.Err, _ = paasErr(err)
	}
	v.Buckets = bs
	v.Rules = map[string][]paas.CleanRule{}
	for _, b := range bs {
		v.Rules[b.Name], _ = u.Paas.Rules(r.Context(), c.Name, name, b.Name)
	}
	u.render(w, r, status, "buckets", v)
}

func (u *UI) bucketsList(w http.ResponseWriter, r *http.Request) {
	if c, name := u.bucketsCtx(w, r); c != nil {
		u.renderBuckets(w, r, http.StatusOK, c, name, &view{})
	}
}

// bucketsAct runs one change and goes back to the list with its outcome.
func (u *UI) bucketsAct(done string, f func(r *http.Request, c *store.Context, name string) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, 1<<14)
		c, name := u.bucketsCtx(w, r)
		if c == nil {
			return
		}
		if err := f(r, c, name); err != nil {
			msg, _ := paasErr(err)
			redirect(w, r, bucketsBase(c.Name, name), "", msg)
			return
		}
		redirect(w, r, bucketsBase(c.Name, name), done, "")
	}
}

func (u *UI) bucketCreate() http.HandlerFunc {
	return u.bucketsAct("Bucket created.", func(r *http.Request, c *store.Context, name string) error {
		return u.Paas.CreateBucket(r.Context(), c.Name, name, r.FormValue("bucket"))
	})
}

func (u *UI) bucketDelete() http.HandlerFunc {
	return u.bucketsAct("Bucket deleted.", func(r *http.Request, c *store.Context, name string) error {
		return u.Paas.DeleteBucket(r.Context(), c.Name, name, r.PathValue("bucket"))
	})
}

func (u *UI) ruleAdd() http.HandlerFunc {
	return u.bucketsAct("Cleaning rule added.", func(r *http.Request, c *store.Context, name string) error {
		n, _ := strconv.Atoi(r.FormValue("age"))
		mult := map[string]int{"minutes": 1, "hours": 60, "days": 1440}[r.FormValue("unit")]
		if mult == 0 || n < 1 || n > 36500*1440/mult {
			return fmt.Errorf("%w: give the age as a whole number and a unit", paas.ErrInvalid)
		}
		return u.Paas.AddRule(r.Context(), c.Name, name, paas.CleanRule{Bucket: r.PathValue("bucket"),
			Prefix: r.FormValue("prefix"), Pattern: r.FormValue("pattern"), OlderThanMin: n * mult})
	})
}

func (u *UI) ruleDelete() http.HandlerFunc {
	return u.bucketsAct("Cleaning rule removed.", func(r *http.Request, c *store.Context, name string) error {
		return u.Paas.DeleteRule(r.Context(), c.Name, name, r.PathValue("rule"))
	})
}

// ruleRun previews (dry=true) or applies a rule and shows the folders it selected.
func (u *UI) ruleRun(dry bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		c, name := u.bucketsCtx(w, r)
		if c == nil {
			return
		}
		id := r.PathValue("rule")
		fs, err := u.Paas.Clean(r.Context(), c.Name, name, id, dry)
		v := &view{Report: fs, ReportRule: id, ReportDry: dry, ReportShown: true}
		status := http.StatusOK
		if err != nil {
			v.Err, status = paasErr(err)
		}
		u.renderBuckets(w, r, status, c, name, v)
	}
}
